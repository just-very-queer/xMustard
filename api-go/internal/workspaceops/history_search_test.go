package workspaceops

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/budget"
	"xmustard/api-go/internal/redact"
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

// A commit that changed a secret file (a .env) alongside a non-secret one returns
// neither the secret path nor a line of its patch: the page withholds secret paths and
// names the withheld patch in degradations. The pickaxe itself never reads the secret
// file, so the commit is found by its other change and the secret file's lines are not
// what matched.
func TestHistoryDiffWithholdsASecretFilesPatch(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	writeRepoFile(t, root, ".env", "SECRET_TOKEN=super-secret-value\n")
	writeRepoFile(t, root, "src/notes.go", "package src\n\n// the deploy notes\nfunc Notes() {}\n")
	git("add", ".")
	git("commit", "-q", "-m", "add a secret and the deploy notes")
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeDiff, Query: "the deploy notes", Pickaxe: PickaxeString, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total == 0 {
		t.Fatalf("the -S search must find the commit by its non-secret change: %+v", page)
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
		// the withholding note, not the pickaxe-exclusion note: this is about the patch
		if strings.Contains(d, "were withheld from the patch") {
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

// A `-S`/`-G` pickaxe is a content oracle: it answers a bit per call about whether a
// string occurs, or a regex matches, an added or removed line. Left unscoped it reads a
// committed secret file's bytes, so the log always carries the secret-path exclusions —
// scoped to the secret file, to its parent directory, and unscoped each returns no commit,
// and the page names the exclusion.
func TestHistoryPickaxeNeverReadsSecretPaths(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	writeRepoFile(t, root, "config/.env", "API_KEY=sk-live-secret\n")
	writeRepoFile(t, root, "config/.env.example", "API_KEY=from-template\n")
	writeRepoFile(t, root, "config/ok.txt", "nothing secret\n")
	git("add", ".")
	git("commit", "-q", "-m", "add config files")
	for _, probe := range []struct{ pickaxe, query, glob string }{
		{PickaxeRegex, "^API_KEY=sk-live-a", ""},
		{PickaxeRegex, "^API_KEY=sk-live-a", "config/**"},
		// `.` is Git's whole-tree pathspec: the exclusion holds with every path in
		{PickaxeRegex, "^API_KEY=sk-live-a", "."},
		{PickaxeString, "API_KEY=sk-live-secret", ""},
		{PickaxeString, "API_KEY=sk-live-secret", "config/**"},
	} {
		page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
			Mode: HistoryModeCommits, Query: probe.query, Pickaxe: probe.pickaxe, PathGlob: probe.glob, Limit: 10,
		})
		if err != nil {
			t.Fatalf("pickaxe=%s glob=%q: %v", probe.pickaxe, probe.glob, err)
		}
		if page.Total != 0 {
			t.Fatalf("pickaxe=%s glob=%q must not answer from a secret path: %+v", probe.pickaxe, probe.glob, page.Commits)
		}
		named := false
		for _, d := range page.Degradations {
			if strings.Contains(d, "excluded from a -S/-G pickaxe") {
				named = true
			}
		}
		if !named {
			t.Fatalf("pickaxe=%s glob=%q must name the exclusion in degradations: %v", probe.pickaxe, probe.glob, page.Degradations)
		}
	}
	// the exclusion is not a blanket refusal: a matching change in a template's
	// neighbour still answers, and so does a template (its exception is honoured)
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "nothing secret", Pickaxe: PickaxeString, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 {
		t.Fatalf("a non-secret file's change must still be found: %+v", page.Commits)
	}
	page, err = HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "from-template", Pickaxe: PickaxeString, PathGlob: "config/.env.example", Limit: 10,
	})
	if err != nil {
		t.Fatalf("the template exception must stay readable: %v", err)
	}
	if page.Total != 1 {
		t.Fatalf("a .env.example change must be found: %+v", page.Commits)
	}
}

// The path refusal names the secret: a caller cannot point any history lane at one, so
// the pickaxe oracle's inputs are refused before a child runs, not silently dropped.
// Pathspec magic is refused as well: `:(top)` and `:/` would read from the repository's
// top level whatever the caller's cwd, and a caller's own `:(exclude)` would be applied
// after every include and narrow the reach of the secret exclusions this page appends.
func TestHistoryRefusesASecretPathspec(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	for _, glob := range []string{
		".env", "config/.ssh/config", "**/.npmrc", "a,.netrc", ".env.example.bak",
		// a magic prefix names the path behind it; the secret check reads that path
		":(icase).env", ":(glob)**/.env", "a,:(exclude).env",
		// pathspec magic on its own is refused, secret or not
		":(top)README.md", ":/README.md", ":!README.md", ":(glob)**/*.go",
	} {
		_, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
			Mode: HistoryModeCommits, Query: "x", PathGlob: glob, Limit: 5,
		})
		if !IsInvalidInput(err) {
			t.Errorf("path_glob=%q must be refused, got %v", glob, err)
		}
	}
	// the exported Paths list is the same guard as PathGlob, not a second path
	if _, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "x", Paths: []string{":(top).env"}, Limit: 5,
	}); !IsInvalidInput(err) {
		t.Errorf("a magic Paths entry must be refused, got %v", err)
	}
	// a template is not a secret path and is not refused
	if _, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeCommits, Query: "readme", PathGlob: ".env.template", Limit: 5,
	}); err != nil && IsInvalidInput(err) {
		t.Errorf("a template path must not be refused: %v", err)
	}
}

// The generated exclusions cover every name redact's table names and leave exactly the
// three templates readable, at any depth and in any case: this is the property the
// pickaxe's safety rests on, checked against Git itself rather than a copy of its rules.
func TestSecretExclusionPathspecsCoverExactlyTheSecretPaths(t *testing.T) {
	_, _, root, git := historyRepo(t)
	names := []string{
		"matrix/.env", "matrix/.env.local", "matrix/.env.example", "matrix/.env.sample", "matrix/.env.template",
		"matrix/.ENV", "sub/.env", "sub/.env.example", "matrix/.env.example.bak", "matrix/.env.staging",
		".ssh/config", ".ssh/.env.example", "deep/a/.ssh/id_rsa", "id_rsa", "sub/id_ed25519",
		".netrc", "sub/.npmrc", "_netrc", ".dockercfg", ".pypirc", "ok.txt", "src/lib.go",
		// redact folds a name's trailing dots and spaces, so these are secret paths
		// Git's wildmatch reaches only through the fold-run patterns
		"matrix/.env ", "matrix/.env.", "matrix/.env  ", "matrix/.env.. ", "matrix/.netrc.",
		"matrix/id_rsa ", "matrix/id_rsa.", "matrix/.npmrc. ", "matrix/_netrc..",
		// a secret directory with a trailing run in its own name
		"matrix/.ssh /config", "matrix/.ssh./id_ed25519",
		// a longer sibling of a fixed name is no secret and must stay readable; a name
		// `.env.*` reaches (`.env.e`) is a secret, so it is not listed here
		"matrix/id_rsa.pub",
	}
	for _, name := range names {
		writeRepoFile(t, root, name, "x\n")
	}
	git("add", ".")
	git("commit", "-q", "-m", "add the path matrix")
	// quotePath off, as the history children pin it, and `-z` so a recorded name is never
	// quoted and the shared helper's trailing trim cannot eat a name's last space
	args := append([]string{"-c", "core.quotePath=false", "ls-files", "-z", "--"}, secretExclusionPathspecs()...)
	out := git(args...)
	listed := strings.Split(out, "\x00")
	var kept []string
	for _, p := range listed {
		if p != "" && redact.IsSecretPath(p) {
			t.Fatalf("the exclusions let a secret path through: %q", p)
		}
		// every name the matrix seeds is under matrix/ or is one of the two top-level
		// secrets; a trailing space is intact because the listing is NUL-separated
		if strings.Contains(p, "matrix/") || strings.Contains(p, "sub/") || strings.Contains(p, "id_rsa") {
			kept = append(kept, p)
		}
	}
	for _, want := range []string{"matrix/.env.example", "matrix/.env.sample", "matrix/.env.template", "sub/.env.example",
		"matrix/id_rsa.pub"} {
		if !historyContains(kept, want) {
			t.Errorf("a template or a longer sibling must stay readable, %q is missing: %v", want, kept)
		}
	}
}

// diffHeaderPath withholds a name Git still quotes: an unreadable name is counted as a
// secret, never shown as a patch under a guessed path.
func TestDiffHeaderPathWithholdsAQuotedName(t *testing.T) {
	for _, rest := range []string{
		`"a/we\"ird.txt" "b/we\"ird.txt"`,
		`"a/.ssh/id_\"x" "b/.ssh/id_\"x"`,
		`a/noseparator`,
	} {
		path, secret := diffHeaderPath(rest)
		if path != "" || !secret {
			t.Errorf("%q: a quoted or unreadable name must be empty and withheld, got %q,%v", rest, path, secret)
		}
	}
	if path, secret := diffHeaderPath("a/src/lib.go b/src/lib.go"); path != "src/lib.go" || secret {
		t.Errorf("a plain name must read: %q,%v", path, secret)
	}
	if path, secret := diffHeaderPath("a/.env b/.env"); path != ".env" || !secret {
		t.Errorf("a secret name must be secret: %q,%v", path, secret)
	}
}

// runGitStream treats a non-zero exit as a failure even when the child printed output: a
// child killed at the timeout after streaming is not a complete page. Its stderr is
// bounded, so a failing child that floods it cannot grow the page's heap.
func TestRunGitStreamFailsOnNonZeroExitAndBoundsStderr(t *testing.T) {
	_, _, root, _ := historyRepo(t)
	// `git diff --exit-code base` prints the base commit's patch on stdout and exits 1:
	// a child that printed and then failed is an error, not a complete page made of that
	// prefix. (`HEAD^` does not exist at `reviewRepo`'s first commit, so it is not used.)
	out, _, stderr, err := runGitStream(context.Background(), root, []string{"diff", "--exit-code", "HEAD~2", "HEAD"}, 1<<20)
	if err == nil {
		t.Fatalf("a non-zero exit must be an error even with output: %q", out)
	}
	if len(out) == 0 {
		t.Fatalf("the fixture must make the child print before it fails")
	}
	_ = stderr
	// a child that fails without printing still carries Git's diagnosis
	_, _, stderr, err = runGitStream(context.Background(), root, []string{"log", "-n", "1", "--no-such-flag"}, 4096)
	if err == nil {
		t.Fatalf("a non-zero exit must be an error")
	}
	if len(stderr) == 0 {
		t.Fatalf("the failure must carry Git's diagnosis")
	}
	// the stderr bound is the writer's, proved directly: a child that floods stderr
	// cannot grow the page's heap past 4 KiB
	var sink bytes.Buffer
	w := &boundedWriter{buf: &sink, max: 4 << 10}
	flood := bytes.Repeat([]byte("e"), 64<<10)
	if n, werr := w.Write(flood); n != len(flood) || werr != nil {
		t.Fatalf("the writer must accept every byte it drops: n=%d err=%v", n, werr)
	}
	if sink.Len() != 4<<10 {
		t.Fatalf("stderr must be bounded at 4 KiB, kept %d bytes", sink.Len())
	}
	// and a real failing child's stderr still reaches the page
	_, _, stderr, err = runGitStream(context.Background(), root, []string{"no-such-subcommand-xyz"}, 4096)
	if err == nil {
		t.Fatalf("an unknown subcommand must fail")
	}
	if len(stderr) == 0 {
		t.Fatalf("a failing child must carry its diagnosis")
	}
}

// A credential committed into an ordinary file is masked in a mode=diff patch, and the
// page counts the redactions in degradations instead of hiding the edit. The hybrid lane
// masks credential-shaped words in its snippets; before this, mode=diff was the one lane
// that returned a committed token in clear.
func TestHistoryDiffMasksACommittedCredential(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	// built at runtime so the shape never sits in the source as a literal
	token := "ghp_" + strings.Repeat("A1b2C3d4", 5)
	writeRepoFile(t, root, "src/config.go", "package src\n\nconst clientToken = \""+token+"\"\n")
	git("add", ".")
	git("commit", "-q", "-m", "feat: wire the client")
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeDiff, Query: "wire the client", Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total == 0 {
		t.Fatalf("the message search must find the commit: %+v", page)
	}
	sawMasked := false
	for _, c := range page.Commits {
		for _, line := range c.Diff {
			if strings.Contains(line, token) {
				t.Fatalf("a committed credential leaked in the patch: %q", line)
			}
			if strings.Contains(line, "[REDACTED:") {
				sawMasked = true
			}
		}
	}
	if !sawMasked {
		t.Fatalf("the patch must carry the redaction marker: %+v", page.Commits)
	}
	found := false
	for _, d := range page.Degradations {
		if strings.Contains(d, "credential-shaped") && strings.Contains(d, "masked") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the page must name the redaction count in degradations: %v", page.Degradations)
	}
}

// A private key committed under a name the secret-path table does not cover
// (certs/server.key) is masked in a mode=diff patch. The redactor's PEM rule needs the
// BEGIN line and the body together, so masking one hunk line at a time returned every
// body line in clear; each hunk side is now scanned as the text the file held.
func TestHistoryDiffMasksAMultiLinePrivateKey(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	block := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	var body []string
	for _, l := range strings.Split(strings.TrimSpace(block), "\n") {
		if !strings.HasPrefix(l, "-----") {
			body = append(body, l)
		}
	}
	if len(body) < 2 {
		t.Fatalf("the generated key must span several body lines: %q", block)
	}

	dataDir, ws, root, git := historyRepo(t)
	writeRepoFile(t, root, "certs/server.key", block)
	git("add", ".")
	git("commit", "-q", "-m", "chore: add the dev certificate")
	page, err := HistorySearch(context.Background(), dataDir, ws, HistoryRequest{
		Mode: HistoryModeDiff, Query: "dev certificate", Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total == 0 {
		t.Fatalf("the message search must find the commit: %+v", page)
	}
	sawMasked, added := false, 0
	for _, c := range page.Commits {
		for _, line := range c.Diff {
			for _, b := range body {
				if strings.Contains(line, b) {
					t.Fatalf("a private key body line leaked in the patch: %q", line)
				}
			}
			if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++ ") {
				added++
			}
			if strings.Contains(line, "[REDACTED:") {
				sawMasked = true
			}
		}
	}
	if !sawMasked {
		t.Fatalf("the patch must carry the redaction marker: %+v", page.Commits)
	}
	if want := len(body) + 2; added != want {
		t.Fatalf("masking must keep every added line in place: %d added lines, want %d", added, want)
	}
}

// Masking keeps a hunk's line structure: a value spanning lines is masked inside each
// line it covers, prefixes stay, a context-line value is counted once although it is on
// both sides, and lines it does not cover are untouched.
func TestMaskPatchLinesMasksAcrossLinesInPlace(t *testing.T) {
	token := "ghp_" + strings.Repeat("Q1w2E3r4", 5)
	lines := []string{
		"diff --git a/notes.txt b/notes.txt",
		"@@ -1,3 +1,3 @@",
		" context " + token,
		"-old",
		"+new",
		" tail",
	}
	var redacted int
	got := maskPatchLines(append([]string(nil), lines...), &redacted)
	if len(got) != len(lines) {
		t.Fatalf("line count changed: %d, want %d", len(got), len(lines))
	}
	if !strings.HasPrefix(got[2], " context ") || strings.Contains(got[2], token) || !strings.Contains(got[2], "[REDACTED:") {
		t.Fatalf("the context line must keep its prefix and lose the value: %q", got[2])
	}
	for _, i := range []int{0, 1, 3, 4, 5} {
		if got[i] != lines[i] {
			t.Fatalf("line %d must be untouched: %q", i, got[i])
		}
	}
	if redacted != 1 {
		t.Fatalf("a value in a context line is one value, counted %d times", redacted)
	}
}

// Diff metadata is left alone: the secret-path rule governs names, and masking a path
// would make a `diff --git` header disagree with the file list. Only hunk content is
// masked — including an added line that itself starts with `+++ `, which a prefix table
// would have mistaken for a header.
func TestMaskPatchLinesLeavesMetadataAlone(t *testing.T) {
	token := "ghp_" + strings.Repeat("Z9y8X7w6", 5)
	lines := []string{
		"diff --git a/" + token + ".txt b/" + token + ".txt",
		"index 0000000..1111111 100644",
		"--- a/" + token + ".txt",
		"+++ b/" + token + ".txt",
		"@@ -1 +1 @@",
		"-old line",
		"+" + token,
		"+++ " + token,
		"\\ No newline at end of file",
	}
	var redacted int
	got := maskPatchLines(lines, &redacted)
	for i := 0; i < 7; i++ {
		if i == 6 {
			if strings.Contains(got[i], token) || !strings.Contains(got[i], "[REDACTED:") {
				t.Errorf("hunk content must be masked: %q", got[i])
			}
			continue
		}
		if got[i] != lines[i] {
			t.Errorf("metadata line %d must be untouched: %q", i, got[i])
		}
	}
	if strings.Contains(got[7], token) || !strings.Contains(got[7], "[REDACTED:") {
		t.Errorf("an added line beginning with +++ must be masked as content: %q", got[7])
	}
	if got[5] != lines[5] {
		t.Errorf("a clean hunk line must be returned unchanged: %q", got[5])
	}
	if redacted == 0 {
		t.Errorf("the count must name the masked value(s)")
	}
}

// Every history child is admitted through the helper-child pool: past the limit the call
// answers an overload instead of starting an unaccounted Git process.
func TestRunGitStreamTakesAHelperChildSlot(t *testing.T) {
	_, _, root, _ := historyRepo(t)
	saved := budget.Children
	budget.Children = budget.NewChildLimit(1, 50*time.Millisecond)
	defer func() { budget.Children = saved }()
	release, err := budget.Children.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, _, _, err = runGitStream(context.Background(), root, []string{"log", "-n", "1"}, 4096)
	if !errors.Is(err, budget.ErrOverloaded) {
		t.Fatalf("a history child past the helper-child limit must be refused as overloaded, got %v", err)
	}
}
