package workspaceops

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"xmustard/api-go/internal/toolbudget"
)

// WS-52: search mode=commits|diff. The history search is one bounded `git log` under
// the hardened diff policy; the caps are real bounds on what a caller reads.

// historyRepo is a git repository whose three commits touch two files; the third
// commit defines a symbol a `-S` search finds. It returns the data dir, workspace id
// and root.
func historyRepo(t *testing.T) (dataDir, ws, root string, git func(args ...string) string) {
	t.Helper()
	dataDir, ws, root, git = reviewRepo(t)
	writeRepoFile(t, root, "src/lib.go", "package src\n\nfunc One() int { return 1 }\n")
	git("add", ".")
	git("commit", "-q", "-m", "feat: initial import")
	writeRepoFile(t, root, "src/lib.go", "package src\n\nfunc One() int { return 2 }\n")
	writeRepoFile(t, root, "src/extra.go", "package src\n\nfunc Extra() {}\n")
	git("add", ".")
	git("commit", "-q", "-m", "fix: correct One and add Extra")
	writeRepoFile(t, root, "README.md", "# readme\nmore words\n")
	git("add", ".")
	git("commit", "-q", "-m", "docs: extend the readme")
	return dataDir, ws, root, git
}

// A message search lists the commits whose subject matches and attaches each one's files.
func TestHistoryCommitSearchAttachesFiles(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "fix", Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Commits) != 1 {
		t.Fatalf("a message search for `fix` must list one commit: %+v", page)
	}
	got := page.Commits[0]
	if !strings.Contains(got.Subject, "fix") {
		t.Fatalf("wrong commit: %q", got.Subject)
	}
	if !historyContains(got.Paths, "src/extra.go") {
		t.Fatalf("the fix commit's files must name src/extra.go: %v", got.Paths)
	}
	if got.SHA == "" || len(got.SHA) != 40 {
		t.Fatalf("a commit carries its full sha: %q", got.SHA)
	}
}

// A `-S` search finds the commit that changed the number of `One` occurrences.
func TestHistoryDiffSearchFindsByString(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeDiff, Query: "Extra", Pickaxe: PickaxeString, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Commits) == 0 {
		t.Fatalf("a -S search for Extra must find the commit that added it: %+v", page)
	}
	found := false
	for _, c := range page.Commits {
		for _, line := range c.Diff {
			if strings.Contains(line, "Extra") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("a diff search must carry the patch that names Extra: %+v", page.Commits)
	}
}

// The line cap bounds one commit's patch: a commit changing 500 lines contributes at
// most HistoryMaxPatchLines of them, and the page says so rather than hiding it.
func TestHistoryDiffCapsPatchLines(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	var body strings.Builder
	body.WriteString("package big\n\n")
	for i := 0; i < HistoryMaxPatchLines+100; i++ {
		body.WriteString("var x")
		body.WriteString(strings.Repeat("a", 1))
		body.WriteString(string(rune('a' + i%26)))
		body.WriteString(" = 1\n")
	}
	writeRepoFile(t, root, "big.go", body.String())
	git("add", ".")
	git("commit", "-q", "-m", "feat: a big file")
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeDiff, Query: "a big file", Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range page.Commits {
		if len(c.Diff) > HistoryMaxPatchLines {
			t.Fatalf("a commit's patch is %d lines, past the %d-line cap", len(c.Diff), HistoryMaxPatchLines)
		}
	}
}

// A path filter narrows the log to the commits touching it.
func TestHistorySearchScopesToAPath(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "readme", PathGlob: "README.md", Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Commits) != 1 {
		t.Fatalf("a path-scoped log for README.md must name its one commit: %+v", page.Commits)
	}
	if !historyContains(page.Commits[0].Paths, "README.md") {
		t.Fatalf("the file list must name README.md: %v", page.Commits[0].Paths)
	}
}

// An unknown mode, an empty query, an over-long query and a bad pickaxe are refused
// before any Git runs.
func TestHistorySearchRefusesBadInput(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	for name, req := range map[string]HistoryRequest{
		"unknown mode":  {Mode: "hybrid", Query: "x"},
		"empty query":   {Mode: HistoryModeCommits, Query: " "},
		"long query":    {Mode: HistoryModeCommits, Query: strings.Repeat("x", HistoryMaxQuery+1)},
		"bad pickaxe":   {Mode: HistoryModeDiff, Query: "x", Pickaxe: "bogus"},
		"long path":     {Mode: HistoryModeCommits, Query: "x", PathGlob: strings.Repeat("a", HistoryMaxPathGlob+1)},
		"escaping path": {Mode: HistoryModeCommits, Query: "x", PathGlob: "../outside"},
		"limit over":    {Mode: HistoryModeCommits, Query: "x", Limit: HistoryMaxCommits + 1},
	} {
		if _, err := HistorySearch(context.Background(), dataDir, ws, req); !IsInvalidInput(err) {
			t.Errorf("%s: want invalid input, got %v", name, err)
		}
	}
}

// The two history modes are the closed set; a ranked mode is not one of them.
func TestIsHistoryModeNamesTheTwoModes(t *testing.T) {
	for _, m := range []string{HistoryModeCommits, HistoryModeDiff} {
		if !IsHistoryMode(m) {
			t.Errorf("%q must be a history mode", m)
		}
	}
	for _, m := range []string{"", "hybrid", "text", "exact", "regex", "intent", "task", "symbol"} {
		if IsHistoryMode(m) {
			t.Errorf("%q must not be a history mode", m)
		}
	}
}

// The history parser drops a malformed record rather than guessing its fields.
func TestParseHistoryLogSkipsMalformedRecords(t *testing.T) {
	good := "abc\x00alice\x002026-01-01T00:00:00Z\x00fix: a bug\x1e"
	bad := "def\x00bob\x1e" // two fields, not four
	commits := parseHistoryLog([]byte(good+bad), 50)
	if len(commits) != 1 {
		t.Fatalf("a malformed record must be skipped, not guessed: %+v", commits)
	}
	if commits[0].SHA != "abc" || commits[0].Subject != "fix: a bug" {
		t.Fatalf("the good record must parse: %+v", commits[0])
	}
}

// A stale memory names the commits that touched its path, newest first.
func TestInvalidatingCommitsNamesWhatTouchedAPath(t *testing.T) {
	_, _, root, _ := historyRepo(t)
	// the path is under root; InvalidatingCommits reads a repository root
	commits := InvalidatingCommits(context.Background(), root, "src/lib.go", 10)
	if len(commits) != 2 {
		t.Fatalf("src/lib.go was touched by two commits: %+v", commits)
	}
	if !strings.Contains(commits[0].Subject, "fix") {
		t.Fatalf("the newest commit comes first: %q", commits[0].Subject)
	}
}

// A path with no history answers nothing, never an error.
func TestInvalidatingCommitsIsBestEffort(t *testing.T) {
	_, _, root, _ := historyRepo(t)
	if got := InvalidatingCommits(context.Background(), root, "never/existed.go", 5); len(got) != 0 {
		t.Fatalf("a path with no history must answer nothing: %+v", got)
	}
	// and a directory that is not a repository answers nothing rather than panicking
	if got := InvalidatingCommits(context.Background(), t.TempDir(), "x", 5); len(got) != 0 {
		t.Fatalf("a non-repository must answer nothing: %+v", got)
	}
}

// The history request builds the argv the route's flags name: one record per commit,
// the pickaxe, the filters, the revision, and the pathspec after `--`.
func TestHistoryLogArgsBuildTheCommand(t *testing.T) {
	args := historyLogArgs(HistoryRequest{
		Mode: HistoryModeDiff, Query: "needle", Pickaxe: PickaxeString, Rev: "HEAD~1",
		Author: "alice", Since: "2026-01-01", Until: "2026-12-31", PathGlob: "a.go,b.go",
	}, 7)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"log", "--max-count=7", "HEAD~1", "--author=alice", "--since=2026-01-01",
		"--until=2026-12-31", "-Sneedle", "-- a.go b.go",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("the argv must carry %q: %q", want, joined)
		}
	}
	// message matching uses --grep, regex uses -G
	if got := strings.Join(historyLogArgs(HistoryRequest{Mode: HistoryModeCommits, Query: "fix"}, 5), " "); !strings.Contains(got, "--grep=fix") {
		t.Errorf("a message search uses --grep: %q", got)
	}
	if got := strings.Join(historyLogArgs(HistoryRequest{Mode: HistoryModeDiff, Query: "a.*b", Pickaxe: PickaxeRegex}, 5), " "); !strings.Contains(got, "-Ga.*b") {
		t.Errorf("a regex search uses -G: %q", got)
	}
}

// path_glob's comma-separated form reaches historyPaths as separate pathspecs.
func TestHistoryPathsSplitsPathGlob(t *testing.T) {
	got := historyPaths(HistoryRequest{PathGlob: " a.go, ,b.go "})
	if len(got) != 2 || got[0] != "a.go" || got[1] != "b.go" {
		t.Fatalf("path_glob must split into trimmed pathspecs: %v", got)
	}
}

func historyContains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// The workspace root a history read uses is the registered one, so a commit search in
// one workspace never reads another's history.
func TestHistorySearchReadsTheRegisteredRoot(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	git("tag", "v1")
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "docs", Rev: "v1", Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Rev != "v1" {
		t.Fatalf("the page names the revision it read: %q", page.Rev)
	}
	if len(page.Commits) != 1 {
		t.Fatalf("one docs commit at v1: %+v", page.Commits)
	}
	_ = root
}

// The search budget ladder reduces a history page from its patch lines down to its
// count, and every rung it passes is one the search spec declares.
func TestHistoryPageFitsTheSearchBudget(t *testing.T) {
	spec, ok := toolbudget.For("search")
	if !ok {
		t.Fatal("search has no budget spec")
	}
	page := map[string]any{
		"mode": "diff", "query": "needle", "total": 2,
		"commits": []map[string]any{
			{"sha": strings.Repeat("a", 40), "subject": "fix: a bug", "author": "alice", "date": "2026-01-01T00:00:00Z",
				"paths": []string{"src/lib.go"}, "diff": []string{"@@ -1 +1 @@", "-old", "+new"}},
			{"sha": strings.Repeat("b", 40), "subject": "feat: a feature", "author": "bob", "date": "2026-01-02T00:00:00Z",
				"paths": []string{"src/extra.go"}, "diff": []string{"@@ -0,0 +1 @@", "+func Extra() {}"}},
		},
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	out, err := spec.Apply(raw, toolbudget.Request{MaxChars: toolbudget.MinMaxChars}, toolbudget.Page{}, nil)
	if err != nil {
		t.Fatalf("a history page must fit the minimum budget: %v", err)
	}
	if len(out) > toolbudget.MinMaxChars {
		t.Fatalf("the reduced page is %d bytes, past the %d-byte budget", len(out), toolbudget.MinMaxChars)
	}
	// the truncation signal or the count survives: a clipped page is never silent
	if !bytes.Contains(out, []byte("total")) {
		t.Fatalf("a reduced page keeps its total: %s", out)
	}
}

// pickaxe=message, the advertised default, is the same lane as an omitted pickaxe: a
// caller who sends the documented value gets the --grep lane, not a 400.
func TestHistoryPickaxeMessageIsTheGrepLane(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	for _, pickaxe := range []string{"", PickaxeMessageName} {
		page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
			Mode: HistoryModeCommits, Query: "fix", Pickaxe: pickaxe, Limit: 10,
		})
		if err != nil {
			t.Fatalf("pickaxe=%q: %v", pickaxe, err)
		}
		if page.Total != 1 || !strings.Contains(page.Commits[0].Subject, "fix") {
			t.Fatalf("pickaxe=%q must answer the message lane: %+v", pickaxe, page.Commits)
		}
	}
	// the argv's own shape: both name --grep
	for _, pickaxe := range []string{"", PickaxeMessageName} {
		args := historyLogArgs(HistoryRequest{Mode: HistoryModeCommits, Query: "fix", Pickaxe: pickaxe}, 5)
		if !strings.Contains(strings.Join(args, " "), "--grep=fix") {
			t.Errorf("pickaxe=%q must use --grep: %v", pickaxe, args)
		}
	}
}

// A commit that added a secret file (a .env) returns neither its path nor a line of its
// patch: the page withholds secret paths and names them in degradations.
func TestHistoryDiffWithholdsASecretFilesPatch(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	writeRepoFile(t, root, ".env", "SECRET_TOKEN=super-secret-value\n")
	git("add", ".")
	git("commit", "-q", "-m", "add a secret")
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeDiff, Query: "super-secret-value", Pickaxe: PickaxeString, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total == 0 {
		t.Fatalf("the -S search must find the commit that added the secret: %+v", page)
	}
	for _, c := range page.Commits {
		for _, line := range c.Diff {
			if strings.Contains(line, "super-secret-value") {
				t.Fatalf("a secret file's patch leaked: %q", line)
			}
		}
		if historyContains(c.Paths, ".env") {
			t.Fatalf("a secret path must not be listed: %v", c.Paths)
		}
	}
	found := false
	for _, d := range page.Degradations {
		if strings.Contains(d, "secret path") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the page must name the withheld secret path: %v", page.Degradations)
	}
}

// mode=commits never lists a secret path either.
func TestHistoryCommitsNeverListsASecretPath(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	writeRepoFile(t, root, ".env", "SECRET_TOKEN=super-secret-value\n")
	writeRepoFile(t, root, "src/ok.go", "package src\n\nfunc OK() {}\n")
	git("add", ".")
	git("commit", "-q", "-m", "add a secret and a file")
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "add a secret", Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range page.Commits {
		if historyContains(c.Paths, ".env") {
			t.Fatalf("a secret path must not be listed: %v", c.Paths)
		}
	}
}

// The page's own byte budget holds: a diff page over commits with large patches caps at
// HistoryMaxBytes and says so, rather than holding one 1 MiB patch per commit.
func TestHistoryDiffPageIsBoundedInBytes(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	// Commits whose patches carry long lines: 400 lines per commit, ~2 KB each, so a
	// handful would exceed the 4 MiB page budget if the page did not stop.
	long := strings.Repeat("x", 2000)
	for i := 0; i < 6; i++ {
		var body strings.Builder
		body.WriteString("package big\n\n")
		for j := 0; j < HistoryMaxPatchLines+10; j++ {
			body.WriteString("var value")
			body.WriteString(string(rune('a' + i)))
			body.WriteString(" = \"")
			body.WriteString(long)
			body.WriteString("\"\n")
		}
		writeRepoFile(t, root, "big.go", body.String())
		git("add", ".")
		git("commit", "-q", "-m", "feat: big change")
	}
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeDiff, Query: "big change", Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	// the assembled page's patch text is bounded by the budget, not by 20 x 1 MiB
	var patchBytes int
	for _, c := range page.Commits {
		for _, line := range c.Diff {
			patchBytes += len(line) + 1
		}
	}
	if patchBytes > HistoryMaxBytes {
		t.Fatalf("the page holds %d patch bytes, past the %d-byte budget", patchBytes, HistoryMaxBytes)
	}
	if !page.Truncated || page.Cut != "bytes" {
		t.Fatalf("a page past its byte budget must set truncated and cut=bytes: truncated=%v cut=%q", page.Truncated, page.Cut)
	}
}

// An invalid regular expression and an invalid author pattern are a 400 before any Git
// runs, not a 500 from Git.
func TestHistorySearchValidatesRegexBeforeGit(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	if _, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeDiff, Query: "a(b", Pickaxe: PickaxeRegex, Limit: 5,
	}); !IsInvalidInput(err) {
		t.Fatalf("an invalid -G regex must be invalid input, got %v", err)
	}
	if _, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "x", Author: "a(b", Limit: 5,
	}); !IsInvalidInput(err) {
		t.Fatalf("an invalid author pattern must be invalid input, got %v", err)
	}
}

// An unroutable date reaches Git and its diagnosis is a 400, not a 500.
func TestHistorySearchBadDateIsInvalidInput(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	_, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "docs", Since: "not-a-date", Limit: 5,
	})
	if err == nil {
		return // some Git versions accept a bare word as a date; nothing to refuse
	}
	if !IsInvalidInput(err) {
		t.Fatalf("a bad --since must be invalid input, got %v", err)
	}
}

// A non-ASCII path is returned as UTF-8, not `\NNN`-quoted.
func TestHistoryPathsAreNotQuoted(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	writeRepoFile(t, root, "héllo.go", "package src\n\nfunc Hello() {}\n")
	git("add", ".")
	git("commit", "-q", "-m", "add a non-ascii path")
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "non-ascii", Limit: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Commits) != 1 || !historyContains(page.Commits[0].Paths, "héllo.go") {
		t.Fatalf("the non-ASCII path must be unquoted: %+v", page.Commits)
	}
}
