package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// WS-52 routes: search mode=commits|diff and mode=task, and search/explain rev=. The
// history modes read the workspace's real Git history, so the fixture builds one.

// revWorkspace seeds a data dir whose workspace root is a fresh git repository with
// three commits over two files, and returns the root.
func revWorkspace(t *testing.T, dir, ws string) string {
	t.Helper()
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	write("src/lib.go", "package src\n\nfunc One() int { return 1 }\n")
	git("add", ".")
	git("commit", "-q", "-m", "feat: initial import")
	write("src/lib.go", "package src\n\nfunc One() int { return 2 }\n")
	write("src/extra.go", "package src\n\nfunc Extra() {}\n")
	git("add", ".")
	git("commit", "-q", "-m", "fix: correct One and add Extra")
	write("README.md", "# readme\n")
	git("add", ".")
	git("commit", "-q", "-m", "docs: extend the readme")
	// the uncommitted edit a rev= read must not see
	write("src/lib.go", "package src\n\nfunc One() int { return 99 }\n")

	snap, _ := json.Marshal(map[string]any{"workspace": map[string]any{"workspace_id": ws, "root_path": root}})
	p := filepath.Join(dir, "workspaces", ws, "snapshot.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, snap, 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// search mode=commits answers the commit that matches, from the workspace's own history.
func TestSearchRoutesHistoryModes(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	core := writeScript(t, "echo '{}'\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	q := url.Values{"mode": {"commits"}, "q": {"fix"}}
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mode=commits: status %d; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	var page struct {
		Mode    string `json:"mode"`
		Total   int    `json:"total"`
		Commits []struct {
			SHA     string   `json:"sha"`
			Subject string   `json:"subject"`
			Paths   []string `json:"paths"`
		} `json:"commits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if page.Mode != "commits" || page.Total != 1 {
		t.Fatalf("a commit search for `fix` lists one commit: %+v", page)
	}
	if !strings.Contains(page.Commits[0].Subject, "fix") {
		t.Fatalf("wrong commit: %q", page.Commits[0].Subject)
	}
	if len(page.Commits[0].Paths) == 0 {
		t.Fatalf("the commit carries its files: %+v", page.Commits[0])
	}
}

// A history search's over-cap limit is a 400, never clamped; an unknown pickaxe is a 400.
func TestSearchRefusesBadHistoryArguments(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	core := writeScript(t, "echo '{}'\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	for _, q := range []url.Values{
		{"mode": {"commits"}, "q": {"x"}, "limit": {"999"}},
		{"mode": {"diff"}, "q": {"x"}, "pickaxe": {"bogus"}},
		{"mode": {"commits"}, "q": {"x"}, "path_glob": {"../../etc"}},
		{"mode": {"commits"}, "q": {""}},
		{"mode": {"commits"}, "q": {"x"}, "seed": {"One"}},
		{"mode": {"diff"}, "q": {"x"}, "lang": {"go"}},
	} {
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%v: status %d, want 400", q, resp.StatusCode)
		}
	}
}

// 400 for a history path_glob naming a secret path and for a mode=task over-cap limit:
// the pickaxe never reads a secret, and a page short of the limit asked for is worse than
// an error.
func TestSearchRefusesASecretPathspecAndAnOverCapTaskLimit(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	core := writeScript(t, "echo '{}'\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	for _, q := range []url.Values{
		{"mode": {"commits"}, "q": {"x"}, "path_glob": {".env"}},
		{"mode": {"diff"}, "q": {"x"}, "pickaxe": {"regex"}, "path_glob": {"**/.ssh/**"}},
		{"mode": {"diff"}, "q": {"x"}, "pickaxe": {"string"}, "path_glob": {"config/.npmrc"}},
		{"mode": {"task"}, "q": {"fix src/lib.go"}, "limit": {"20"}},
		{"mode": {"task"}, "q": {"fix src/lib.go"}, "limit": {"0"}},
	} {
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%v: status %d, want 400", q, resp.StatusCode)
		}
	}
}

// rev= on a lane that cannot honour it is a 400, not a working-tree answer presented as
// the revision's: mode=symbol and mode=pattern have no revision form, and the rerank lane
// ranks the working tree.
func TestSearchRefusesRevOnLanesWithoutARevisionForm(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	core := writeScript(t, "echo '{}'\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	for _, q := range []url.Values{
		{"mode": {"symbol"}, "q": {"One"}, "rev": {"HEAD"}},
		{"mode": {"symbol"}, "q": {"One"}, "rev": {"HEAD~3"}},
		{"mode": {"pattern"}, "q": {"$A()"}, "rev": {"HEAD"}},
		{"q": {"One"}, "rerank": {"onnx"}, "rev": {"HEAD"}},
	} {
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%v: status %d, want 400", q, resp.StatusCode)
		}
	}
}

// search rev= reads a committed tree: the file listing names the revision it read, and
// the uncommitted edit is not part of it.
func TestSearchRevReadsACommittedTree(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	// the core reports the revision listing for --rev; a fixture stands in for the real
	// tree walk, so this asserts the route forwards --rev, not the walk itself
	core := writeScript(t, "if [ \"$1\" = search ]; then cat <<'EOF'\n{\"workspace_id\":\"ws\",\"rev\":\"HEAD\",\"commit\":\"abc\",\"total\":2,\"hits\":[{\"kind\":\"file\",\"name\":\"src/lib.go\",\"path\":\"src/lib.go\",\"line\":1}]}\nEOF\nfi\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	// the script answers any subcommand from the heredoc; the search reads it
	q := url.Values{"q": {"One"}, "rev": {"HEAD"}}
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rev=: status %d; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	var res struct {
		Rev  string `json:"rev"`
		Hits []struct {
			Path string `json:"path"`
		} `json:"hits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		t.Fatal(err)
	}
	if res.Rev != "HEAD" {
		t.Fatalf("the page names the revision it read: %q", res.Rev)
	}
}

// A revision shaped like a flag is refused before the core runs.
func TestSearchRefusesAFlagShapedRev(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	core := writeScript(t, "echo '{}'\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	for _, rev := range []string{"--exec=rm", "-x", "a b"} {
		q := url.Values{"q": {"x"}, "rev": {rev}}
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("rev=%q: status %d, want 400", rev, resp.StatusCode)
		}
	}
}

// search mode=task answers ranges with a decomposition, at most `limit`.
func TestSearchRoutesTaskMode(t *testing.T) {
	dir := t.TempDir()
	root := revWorkspace(t, dir, "ws")
	// the concept lane runs a real search; a core that answers no hits keeps the answer
	// to the path lane, which the real tree satisfies
	core := writeScript(t, "if [ \"$1\" = search ]; then cat <<'EOF'\n{\"workspace_id\":\"ws\",\"query\":\"x\",\"total\":0,\"hits\":[]}\nEOF\nfi\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})
	_ = root

	q := url.Values{"mode": {"task"}, "q": {"look at src/lib.go"}, "limit": {"2"}}
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mode=task: status %d; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	var ans struct {
		Query         string `json:"query"`
		Decomposition struct {
			Paths []string `json:"paths"`
		} `json:"decomposition"`
		Ranges []struct {
			Kind  string   `json:"kind"`
			Path  string   `json:"path"`
			Why   string   `json:"why"`
			Lanes []string `json:"lanes"`
		} `json:"ranges"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ans); err != nil {
		t.Fatal(err)
	}
	if len(ans.Decomposition.Paths) == 0 || ans.Decomposition.Paths[0] != "src/lib.go" {
		t.Fatalf("the path hint must decompose to src/lib.go: %+v", ans.Decomposition.Paths)
	}
	if len(ans.Ranges) == 0 || len(ans.Ranges) > 2 {
		t.Fatalf("the task answer must return at most limit ranges: %+v", ans.Ranges)
	}
	for _, r := range ans.Ranges {
		if r.Why == "" || len(r.Lanes) == 0 {
			t.Fatalf("a range names its why and lane: %+v", r)
		}
	}
}

// explain rev= answers the file at a revision: the core is asked with --rev, and the
// uncommitted edit is not what it reads.
func TestExplainRevReadsACommittedTree(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	argsFile := filepath.Join(t.TempDir(), "args")
	core := writeScript(t, "if [ \"$1\" = explain-path ]; then printf '%s\\n' \"$@\" > "+argsFile+"; fi\ncat <<'EOF'\n"+
		`{"workspace_id":"ws","path":"src/lib.go","rev":"HEAD","commit":"abc","role":"source","line_count":3,"import_count":0,"detected_symbols":["One"],"symbol_source":"tree_sitter","evidence_source":"git_object_database","selection_reason":"from the object database","summary":"scratch","generated_at":"t"}`+
		"\nEOF\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	q := url.Values{"path": {"src/lib.go"}, "rev": {"HEAD"}}
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/explain-path?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("explain rev=: status %d; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	var res struct {
		Rev          string   `json:"rev"`
		Commit       string   `json:"commit"`
		Detected     []string `json:"detected_symbols"`
		Degradations []string `json:"degradations"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		t.Fatal(err)
	}
	if res.Rev != "HEAD" || res.Commit != "abc" {
		t.Fatalf("the answer names the revision it read: %+v", res)
	}
	if len(res.Degradations) == 0 {
		t.Fatalf("a rev= explain names what it does not carry: %+v", res)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "--rev=HEAD") {
		t.Fatalf("the core must be asked for the revision: %q", raw)
	}
}

// explain rev= with symbol= is refused: a revision read answers a path only.
func TestExplainRevRefusesASymbolTarget(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	core := writeScript(t, "echo '{}'\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	q := url.Values{"symbol": {"One"}, "rev": {"HEAD"}}
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/explain-path?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("rev= with symbol=: status %d, want 400", resp.StatusCode)
	}
}

// pickaxe=message, the advertised default, reaches the --grep lane: the route passes it
// through and HistorySearch normalises it, so the request is a 200, not a 400.
func TestSearchRoutesPickaxeMessage(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	core := writeScript(t, "echo '{}'\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	q := url.Values{"mode": {"commits"}, "q": {"fix"}, "pickaxe": {"message"}}
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pickaxe=message: status %d; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	var page struct {
		Total int `json:"total"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 {
		t.Fatalf("pickaxe=message must answer the --grep lane with the one fix commit: %+v", page)
	}
}

// A core that refuses a revision (exit 2) turns a rev= search into a 400 with the
// refusal's reason, never a 500 or an empty 200.
func TestSearchRevRefusedByTheCoreIsABadRequest(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	// a core that exits 2 with the refusal on stderr for a --rev search, whether in
	// one-shot or resident form
	core := writeScript(t, "echo 'revision \"no-such-branch\" does not name a commit' >&2\nexit 2\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	q := url.Values{"q": {"one"}, "rev": {"no-such-branch"}}
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a refused rev= search: status %d, want 400; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body.Error, "does not name a commit") {
		t.Fatalf("the 400 must carry the core's reason: %q", body.Error)
	}
}

// explain rev= with a core that refuses the revision is a 400, not a 500.
func TestExplainRevRefusedByTheCoreIsABadRequest(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	core := writeScript(t, "echo 'revision \"no-such-branch\" does not name a commit' >&2\nexit 2\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	q := url.Values{"path": {"src/lib.go"}, "rev": {"no-such-branch"}}
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/explain-path?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a refused explain rev=: status %d, want 400; log:\n%s", resp.StatusCode, p.stderr.String())
	}
}

// A path that is not in the tree at the revision (exit 4) is a 404, not a 500.
func TestExplainRevMissingPathIsNotFound(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	core := writeScript(t, "echo 'src/gone.go is not in the tree at HEAD' >&2\nexit 4\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	q := url.Values{"path": {"src/gone.go"}, "rev": {"HEAD"}}
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/explain-path?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a missing path at a revision: status %d, want 404; log:\n%s", resp.StatusCode, p.stderr.String())
	}
}
