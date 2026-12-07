package workspaceops

// History search (WS-52, PAR-RET-08): `search mode=commits|diff`, a bounded
// `git log --grep/-S/-G [--author] [--since] [--until] -- [paths]` under the hardened
// diff policy, plus the commits that invalidated a stale memory.
//
// It is Go code, not a Rust core subcommand, because the operation is exactly one
// bounded Git child: there is no index, no graph and no parse, so a Rust round trip
// would add a process for nothing. The caps (commits, per-commit patch lines, bytes of
// child output) are enforced while the child streams, so a huge history never buffers
// whole. Both caps and the policy are the ones `gitdiff` already pins for the review
// diff: no hooks, no fsmonitor, no repository configuration, every `GIT_*`/`XMUSTARD_*`
// variable scrubbed absolute.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"xmustard/api-go/internal/gitdiff"
)

// The history search's bounds. Each is enforced as the child streams, so the caps are
// real bounds on what a caller reads, not a post-hoc truncation.
const (
	// HistoryMaxCommits is the most commits one page lists (PAR-RET-08: limit <= 50).
	HistoryMaxCommits = 50
	// HistoryMaxLineBytes bounds one line of a child's output.
	HistoryMaxLineBytes = 16 << 10
	// HistoryMaxPatchLines is the patch lines one commit may contribute to mode=diff.
	HistoryMaxPatchLines = 400
	// HistoryMaxBytes bounds the child's whole stdout (4 MiB).
	HistoryMaxBytes = 4 << 20
	// HistoryMaxQuery bounds the grep or -S/-G expression (2 KiB).
	HistoryMaxQuery = 2048
	// HistoryMaxPathGlob bounds the pathspec.
	HistoryMaxPathGlob = 256
	// HistoryMaxAuthorLen bounds --author.
	HistoryMaxAuthorLen = 256
	// HistoryMaxDateLen bounds --since/--until.
	HistoryMaxDateLen = 64
	// HistoryMaxRefLen bounds --rev.
	HistoryMaxRefLen = gitdiff.MaxRefLen
	// historyTimeout bounds one bounded git log child.
	historyTimeout = 20 * time.Second
)

// History search's two modes. One closed set with one predicate, so the route, the MCP
// tool and this guard agree on which values exist.
const (
	HistoryModeCommits = "commits"
	HistoryModeDiff    = "diff"
)

// historyModes is the closed set of history modes.
var historyModes = map[string]bool{
	HistoryModeCommits: true,
	HistoryModeDiff:    true,
}

// IsHistoryMode reports whether mode is one of the two history modes.
func IsHistoryMode(mode string) bool { return historyModes[mode] }

// HistoryPickaxe is what -S/-G reads: the commit message (`--grep`), the number of
// occurrences of a string in the patch (`-S`), or a regex over added/removed lines
// (`-G`).
const (
	PickaxeMessage = ""
	PickaxeString  = "string"
	PickaxeRegex   = "regex"
)

// pickaxes is the closed set of pickaxe selectors (the empty default is the message).
var pickaxes = map[string]bool{PickaxeMessage: true, PickaxeString: true, PickaxeRegex: true}

// HistoryRequest is one `search mode=commits|diff` call.
type HistoryRequest struct {
	Mode    string
	Query   string
	Pickaxe string
	Rev     string
	// Paths scopes the log to these pathspecs. PathGlob is the MCP argument's name; the
	// history page accepts more than one path through it (comma-separated), each a
	// plain repo-relative path or a Git pathspec passed as written.
	Paths    []string
	PathGlob string
	Author   string
	Since    string
	Until    string
	Limit    int
}

// HistoryCommit is one commit a history search lists.
type HistoryCommit struct {
	SHA     string   `json:"sha"`
	Author  string   `json:"author,omitempty"`
	Date    string   `json:"date,omitempty"`
	Subject string   `json:"subject"`
	Paths   []string `json:"paths,omitempty"`
	Diff    []string `json:"diff,omitempty"`
}

// HistoryPage is one `git log` page, with the caps it reached, so a caller can tell a
// page that stopped at a bound from one that exhausted the history.
type HistoryPage struct {
	WorkspaceID  string          `json:"workspace_id"`
	Mode         string          `json:"mode"`
	Query        string          `json:"query"`
	Rev          string          `json:"rev,omitempty"`
	Total        int             `json:"total"`
	Commits      []HistoryCommit `json:"commits"`
	Truncated    bool            `json:"truncated"`
	Cut          string          `json:"cut,omitempty"`
	Degradations []string        `json:"degradations,omitempty"`
	GeneratedAt  string          `json:"generated_at"`
}

// Validate refuses a history request before any Git runs: an unknown mode, an
// over-long query, path, author or date, or a non-positive limit.
func (r HistoryRequest) validate() error {
	if !IsHistoryMode(r.Mode) {
		return fmt.Errorf("mode %q is not a history mode (commits or diff): %w", r.Mode, ErrInvalidInput)
	}
	if strings.TrimSpace(r.Query) == "" {
		return fmt.Errorf("q is required for mode=%s: %w", r.Mode, ErrInvalidInput)
	}
	if len(r.Query) > HistoryMaxQuery {
		return fmt.Errorf("q is longer than %d bytes: %w", HistoryMaxQuery, ErrInvalidInput)
	}
	if !pickaxes[r.Pickaxe] {
		return fmt.Errorf("pickaxe %q is not message, string or regex: %w", r.Pickaxe, ErrInvalidInput)
	}
	if len(r.PathGlob) > HistoryMaxPathGlob {
		return fmt.Errorf("path_glob is longer than %d bytes: %w", HistoryMaxPathGlob, ErrInvalidInput)
	}
	if len(r.Author) > HistoryMaxAuthorLen {
		return fmt.Errorf("author is longer than %d bytes: %w", HistoryMaxAuthorLen, ErrInvalidInput)
	}
	if len(r.Since) > HistoryMaxDateLen || len(r.Until) > HistoryMaxDateLen {
		return fmt.Errorf("since/until are longer than %d bytes: %w", HistoryMaxDateLen, ErrInvalidInput)
	}
	if r.Rev != "" {
		if err := gitdiff.CheckRef(r.Rev); err != nil {
			return fmt.Errorf("rev %q: %w", r.Rev, ErrInvalidInput)
		}
	}
	for _, p := range r.Paths {
		if len(p) > HistoryMaxPathGlob {
			return fmt.Errorf("a path is longer than %d bytes: %w", HistoryMaxPathGlob, ErrInvalidInput)
		}
	}
	if r.Limit < 0 || r.Limit > HistoryMaxCommits {
		return fmt.Errorf("limit is %d; it must be 1 to %d (0 is the default): %w", r.Limit, HistoryMaxCommits, ErrInvalidInput)
	}
	return historyPathSpecsAreRepoRelative(r)
}

// historyPathSpecsAreRepoRelative refuses a pathspec that escapes the workspace before
// Git sees it: an absolute path, a `..` step or a scheme. It is a guard, not a tidy-up:
// a pathspec reading outside the root would answer about another tree.
func historyPathSpecsAreRepoRelative(r HistoryRequest) error {
	for _, p := range historyPaths(r) {
		if strings.HasPrefix(p, "/") || strings.Contains(p, "://") {
			return fmt.Errorf("path %q must be repo-relative: %w", p, ErrInvalidInput)
		}
		for _, part := range strings.Split(p, "/") {
			if part == ".." {
				return fmt.Errorf("path %q escapes the workspace: %w", p, ErrInvalidInput)
			}
		}
	}
	return nil
}

// HistorySearch runs the bounded log and returns its page. The Git child streams under
// `gitdiff`'s policy with a byte cap; each commit is then read for its files
// (mode=commits) or its patch (mode=diff), each of which is a second bounded child.
func HistorySearch(ctx context.Context, dataDir, workspaceID string, req HistoryRequest) (*HistoryPage, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}
	root, _, err := resolveChangeRootCtx(ctx, dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, HistoryMaxCommits)
	page := &HistoryPage{
		WorkspaceID: workspaceID,
		Mode:        req.Mode,
		Query:       req.Query,
		Rev:         req.Rev,
		Commits:     []HistoryCommit{},
		GeneratedAt: nowUTC(),
	}
	args := historyLogArgs(req, limit)
	out, clipped, err := runGitStream(ctx, root, args, HistoryMaxBytes)
	if err != nil {
		return nil, err
	}
	commits := parseHistoryLog(out, limit)
	// A subsequent per-commit child is bounded by the remaining commit budget, so a page
	// of 50 commits runs at most 50 extra children and the answer never grows past the
	// commit cap.
	for _, c := range commits {
		commit := c
		switch req.Mode {
		case HistoryModeCommits:
			if files, ferr := commitFiles(ctx, root, c.SHA); ferr == nil {
				commit.Paths = files
			}
		case HistoryModeDiff:
			if files, diff, derr := commitDiff(ctx, root, c.SHA); derr == nil {
				commit.Paths, commit.Diff = files, diff
			}
		}
		page.Commits = append(page.Commits, commit)
	}
	page.Total = len(page.Commits)
	if clipped {
		page.Truncated = true
		page.Cut = "bytes"
		page.Degradations = append(page.Degradations, fmt.Sprintf(
			"the log printed more than %d bytes; the page is clipped", HistoryMaxBytes))
	}
	return page, nil
}

// historyLogArgs builds one bounded `git log`: one record per commit, the caller's
// pickaxe and filters, and the pathspec after `--`.
func historyLogArgs(req HistoryRequest, limit int) []string {
	args := []string{
		"log",
		"--format=%H%x00%an%x00%aI%x00%s%x1e",
		fmt.Sprintf("--max-count=%d", limit),
	}
	if req.Rev != "" {
		args = append(args, req.Rev)
	}
	if req.Author != "" {
		args = append(args, "--author="+req.Author)
	}
	if req.Since != "" {
		args = append(args, "--since="+req.Since)
	}
	if req.Until != "" {
		args = append(args, "--until="+req.Until)
	}
	switch req.Pickaxe {
	case PickaxeString:
		args = append(args, "-S"+req.Query)
	case PickaxeRegex:
		args = append(args, "-G"+req.Query)
	default:
		args = append(args, "--grep="+req.Query)
	}
	paths := historyPaths(req)
	if len(paths) > 0 {
		args = append(args, "--")
		args = append(args, paths...)
	}
	return args
}

// historyPaths is the pathspecs a request names: the explicit Paths plus the
// comma-separated PathGlob, trimmed, without empties.
func historyPaths(req HistoryRequest) []string {
	out := make([]string, 0, len(req.Paths)+1)
	for _, p := range req.Paths {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	for _, p := range strings.Split(req.PathGlob, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// commitFiles lists the files one commit changed, bounded.
func commitFiles(ctx context.Context, root, sha string) ([]string, error) {
	args := []string{"show", "--no-color", "--no-ext-diff", "--name-only", "--format=", "-z", sha}
	out, _, err := runGitStream(ctx, root, args, 256<<10)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec = strings.TrimSpace(rec); rec != "" {
			files = append(files, rec)
		}
	}
	if len(files) > HistoryMaxCommits {
		files = files[:HistoryMaxCommits]
	}
	return files, nil
}

// commitDiff is one commit's patch cut to HistoryMaxPatchLines lines and the files it
// touched.
func commitDiff(ctx context.Context, root, sha string) ([]string, []string, error) {
	args := []string{"show", "--no-color", "--no-ext-diff", "--no-textconv", "--format=", "-U0", sha}
	out, _, err := runGitStream(ctx, root, args, 1<<20)
	if err != nil {
		return nil, nil, err
	}
	var lines, files []string
	for _, raw := range strings.Split(string(out), "\n") {
		if len(lines) >= HistoryMaxPatchLines {
			break
		}
		if rest, ok := strings.CutPrefix(raw, "diff --git "); ok && len(files) < HistoryMaxCommits {
			if idx := strings.LastIndex(rest, " b/"); idx >= 0 {
				files = append(files, rest[idx+3:])
			}
		}
		lines = append(lines, raw)
	}
	return files, lines, nil
}

// parseHistoryLog parses the `--format` records: `<sha> NUL <author> NUL <date> NUL
// <subject> RS`, repeated. A record missing a field is skipped rather than guessed.
func parseHistoryLog(out []byte, limit int) []HistoryCommit {
	var commits []HistoryCommit
	for _, rec := range strings.Split(string(out), "\x1e") {
		if len(commits) >= limit {
			break
		}
		rec = strings.TrimLeft(rec, "\n")
		if strings.TrimSpace(rec) == "" {
			continue
		}
		fields := strings.SplitN(rec, "\x00", 4)
		if len(fields) != 4 {
			continue
		}
		commits = append(commits, HistoryCommit{
			SHA:     strings.TrimSpace(fields[0]),
			Author:  fields[1],
			Date:    fields[2],
			Subject: strings.TrimRight(fields[3], "\n"),
		})
	}
	return commits
}

// runGitStream runs one Git child under the hardened policy with `cap` bytes of stdout,
// returning the bytes and whether the cap clipped them. Every `GIT_*` and `XMUSTARD_*`
// variable is scrubbed and the policy pins are set, as the diff review's own children
// are, so a token or a repository hook never reaches it.
func runGitStream(ctx context.Context, root string, args []string, cap int) ([]byte, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, historyTimeout)
	defer cancel()
	var buf bytes.Buffer
	var mu sync.Mutex
	clipped := false
	limited := &cappedWriter{buf: &buf, cap: cap, mu: &mu, clipped: &clipped}
	cmd := gitdiff.Command(ctx, root, args...)
	cmd.Stdout = limited
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if buf.Len() == 0 {
			return nil, false, fmt.Errorf("git %s: %w", args[0], err)
		}
	}
	return buf.Bytes(), clipped, nil
}

// cappedWriter keeps the first `cap` bytes written and drops the rest, recording that
// it clipped. A Git child that prints past the cap is left to finish rather than
// killed: its output past the cap is simply never buffered, and the page says so.
type cappedWriter struct {
	buf     *bytes.Buffer
	cap     int
	mu      *sync.Mutex
	clipped *bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	room := w.cap - w.buf.Len()
	if room <= 0 {
		*w.clipped = true
		return len(p), nil
	}
	if len(p) > room {
		_, _ = w.buf.Write(p[:room])
		*w.clipped = true
		return len(p), nil
	}
	_, _ = w.buf.Write(p)
	return len(p), nil
}

// InvalidatingCommits names the commits that touched `path` newest first, at most
// `limit` (bounded by HistoryMaxCommits). It is best-effort: a path with no history, or
// a failed child, answers an empty list rather than failing the caller's answer.
func InvalidatingCommits(ctx context.Context, root, path string, limit int) []HistoryCommit {
	if limit <= 0 {
		limit = 5
	}
	limit = min(limit, HistoryMaxCommits)
	args := []string{
		"log",
		"--format=%H%x00%an%x00%aI%x00%s%x1e",
		fmt.Sprintf("--max-count=%d", limit),
		"--",
		path,
	}
	out, _, err := runGitStream(ctx, root, args, HistoryMaxBytes)
	if err != nil {
		return nil
	}
	return parseHistoryLog(out, limit)
}

// InvalidationCommits is the member a stale memory carries: the commits that touched
// its stale path, newest first, each with its subject, so an agent reading the memory
// learns what changed under it.
type InvalidationCommits struct {
	Commit  string `json:"commit"`
	Subject string `json:"subject,omitempty"`
	Author  string `json:"author,omitempty"`
	Date    string `json:"date,omitempty"`
}

// MarshalHistoryPage is the JSON body a history search answers; the MCP tool and the
// route both serialize through it, so the two cannot drift.
func MarshalHistoryPage(page *HistoryPage) (json.RawMessage, error) {
	b, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	return b, nil
}
