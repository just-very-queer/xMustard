package workspaceops

// History search (WS-52, PAR-RET-08): `search mode=commits|diff`, a bounded
// `git log --grep/-S/-G [--author] [--since] [--until] -- [paths]` under the hardened
// diff policy, plus the commits that invalidated a stale memory.
//
// It is Go code, not a Rust core subcommand, because the operation is exactly one
// bounded Git child: there is no index, no graph and no parse, so a Rust round trip
// would add a process for nothing. The caps (commits, per-commit patch lines, bytes of
// child output, bytes of the whole page) are enforced while the child streams, so a
// huge history never buffers whole. Both caps and the policy are the ones `gitdiff`
// already pins for the review diff: no hooks, no fsmonitor, no repository
// configuration, every `GIT_*`/`XMUSTARD_*` variable scrubbed absolute.
//
// Daemon cost. One page runs one `git log` child and then at most one child per
// commit (its files, or its patch), so a `limit=50 mode=diff` page runs up to 51
// sequential Git children, each bounded by `historyTimeout` (20 s). That is the
// daemon's price for this answer and is recorded on the go_daemon line of the budget
// ledger, not the rust service line. The page's own bytes are capped at
// `HistoryMaxBytes` in total, so the answer never holds 50 per-commit patches.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"xmustard/api-go/internal/gitdiff"
	"xmustard/api-go/internal/redact"
)

// The history search's bounds. Each is enforced as the child streams, so the caps are
// real bounds on what a caller reads, not a post-hoc truncation.
const (
	// HistoryMaxCommits is the most commits one page lists (PAR-RET-08: limit <= 50).
	HistoryMaxCommits = 50
	// HistoryMaxFiles is the most files one commit lists in mode=commits. A file list
	// past it is cut and the page says so.
	HistoryMaxFiles = 50
	// HistoryMaxPatchLines is the patch lines one commit may contribute to mode=diff.
	HistoryMaxPatchLines = 400
	// HistoryMaxBytes bounds the page's own bytes (commit records, paths and patch
	// lines together) and each `git log` child's stdout (4 MiB).
	HistoryMaxBytes = 4 << 20
	// HistoryMaxQuery bounds the grep or -S/-G expression (2 KiB).
	HistoryMaxQuery = 2048
	// HistoryMaxPathGlob bounds the pathspec.
	HistoryMaxPathGlob = 256
	// HistoryMaxAuthorLen bounds --author.
	HistoryMaxAuthorLen = 256
	// HistoryMaxDateLen bounds --since/--until.
	HistoryMaxDateLen = 64
	// historyTimeout bounds one bounded git child.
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
// (`-G`). The message lane is named `message` on the wire and is the empty string
// internally, so omit and `message` are the same request.
const (
	PickaxeMessage = ""
	PickaxeString  = "string"
	PickaxeRegex   = "regex"
)

// PickaxeMessageName is the wire name of the default (message) lane, accepted as an
// explicit value.
const PickaxeMessageName = "message"

// pickaxes is the closed set of pickaxe selectors (the empty default is the message).
var pickaxes = map[string]bool{PickaxeMessage: true, PickaxeString: true, PickaxeRegex: true}

// normalisePickaxe maps the wire value `message` to the internal empty string. An
// omitted pickaxe and an explicit `pickaxe=message` are the same lane, so the
// advertised default is a value a caller can send.
func normalisePickaxe(p string) string {
	if p == PickaxeMessageName {
		return PickaxeMessage
	}
	return p
}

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
// over-long query, path, author or date, a non-positive limit, an invalid regular
// expression, or a revision/grep Git would reject.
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
	pickaxe := normalisePickaxe(r.Pickaxe)
	if !pickaxes[pickaxe] {
		return fmt.Errorf("pickaxe %q is not message, string or regex: %w", r.Pickaxe, ErrInvalidInput)
	}
	switch pickaxe {
	case PickaxeRegex:
		if _, err := regexp.Compile(r.Query); err != nil {
			return fmt.Errorf("q is not a valid regular expression (%v): %w", err, ErrInvalidInput)
		}
	case PickaxeString:
		// -S takes a literal string; nothing to validate beyond the length bound.
	}
	if len(r.PathGlob) > HistoryMaxPathGlob {
		return fmt.Errorf("path_glob is longer than %d bytes: %w", HistoryMaxPathGlob, ErrInvalidInput)
	}
	if len(r.Author) > HistoryMaxAuthorLen {
		return fmt.Errorf("author is longer than %d bytes: %w", HistoryMaxAuthorLen, ErrInvalidInput)
	}
	// --author is a regex to Git too; a pattern Go cannot compile is refused here
	// rather than answered by a 500 from Git. (Go's RE2 is a subset of what Git's
	// basic/extended regexes accept, so a pattern Git would take may be refused; a
	// refusal is the safe direction.)
	if r.Author != "" {
		if _, err := regexp.Compile(r.Author); err != nil {
			return fmt.Errorf("author is not a valid regular expression (%v): %w", err, ErrInvalidInput)
		}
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
// The page's own bytes (records, paths, patches) are capped at HistoryMaxBytes in
// total, so a 50-commit diff page cannot hold 50 MiB of patch text.
func HistorySearch(ctx context.Context, dataDir, workspaceID string, req HistoryRequest) (*HistoryPage, error) {
	req.Pickaxe = normalisePickaxe(req.Pickaxe)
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
	out, clipped, stderr, err := runGitStream(ctx, root, args, HistoryMaxBytes)
	if err != nil {
		return nil, historyGitError("git log", err, stderr)
	}
	commits := parseHistoryLog(out, limit)
	// The page's own budget: records, paths and patch lines together. `git log`'s own
	// stdout is counted first, so a page that is already at its bound attaches nothing.
	pageBytes := len(out)
	secretNote := ""
	for _, c := range commits {
		commit := c
		switch req.Mode {
		case HistoryModeCommits:
			files, fileCut, childClipped, err := commitFiles(ctx, root, c.SHA)
			if err != nil {
				page.Degradations = append(page.Degradations, fmt.Sprintf(
					"commit %s: its file list could not be read and is omitted", shortSHA(c.SHA)))
				break
			}
			commit.Paths = files
			if fileCut {
				page.Degradations = append(page.Degradations, fmt.Sprintf(
					"commit %s: its file list was cut to %d files", shortSHA(c.SHA), HistoryMaxFiles))
			}
			if childClipped {
				page.Degradations = append(page.Degradations, fmt.Sprintf(
					"commit %s: its file list was clipped at the %d-byte child cap", shortSHA(c.SHA), historyFilesBytes))
			}
			pageBytes += historyCommitBytes(commit)
		case HistoryModeDiff:
			if pageBytes >= HistoryMaxBytes {
				page.Truncated, page.Cut = true, "bytes"
				break
			}
			files, patch, childClipped, lineCut, secrets, err := commitDiff(ctx, root, c.SHA)
			if err != nil {
				page.Degradations = append(page.Degradations, fmt.Sprintf(
					"commit %s: its patch could not be read and is omitted", shortSHA(c.SHA)))
				break
			}
			if childClipped {
				page.Degradations = append(page.Degradations, fmt.Sprintf(
					"commit %s: its patch was clipped at the %d-byte child cap", shortSHA(c.SHA), historyPatchBytes))
			}
			if lineCut {
				page.Degradations = append(page.Degradations, fmt.Sprintf(
					"commit %s: its patch was cut to %d lines", shortSHA(c.SHA), HistoryMaxPatchLines))
			}
			if note := secretRefusalNote(secrets); note != "" && note != secretNote {
				secretNote = note
				page.Degradations = append(page.Degradations, note)
			}
			commit.Paths = files
			commit.Diff, pageBytes = fitPatchToBudget(patch, pageBytes)
			if len(commit.Diff) < len(patch) {
				page.Truncated, page.Cut = true, "bytes"
				page.Degradations = append(page.Degradations, fmt.Sprintf(
					"commit %s: its patch was cut by the page's %d-byte budget", shortSHA(c.SHA), HistoryMaxBytes))
			}
		}
		if pageBytes >= HistoryMaxBytes && !page.Truncated {
			page.Truncated, page.Cut = true, "bytes"
			page.Degradations = append(page.Degradations, fmt.Sprintf(
				"the page reached its %d-byte budget; some commits carry no patch or file list", HistoryMaxBytes))
		}
		page.Commits = append(page.Commits, commit)
	}
	page.Total = len(page.Commits)
	if clipped && !page.Truncated {
		page.Truncated = true
		page.Cut = "bytes"
		page.Degradations = append(page.Degradations, fmt.Sprintf(
			"the log printed more than %d bytes; the page is clipped", HistoryMaxBytes))
	}
	return page, nil
}

// historyGitError turns a failed `git log` into a caller error when Git's own diagnosis
// says the request was bad (an invalid date, regex, revision or pathspec), and a plain
// failure otherwise. `stderr` is Git's bounded error text.
func historyGitError(git string, err error, stderr string) error {
	lower := strings.ToLower(stderr)
	for _, bad := range []string{
		"invalid date format", "invalid pattern", "invalid regular expression",
		"bad revision", "unknown revision", "ambiguous argument",
		"no such path", "does not have any commits", "malformed object name",
	} {
		if strings.Contains(lower, bad) {
			return fmt.Errorf("%s: %s: %w", git, strings.TrimSpace(firstLine(stderr)), ErrInvalidInput)
		}
	}
	return fmt.Errorf("%s: %w", git, err)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

// shortSHA names a commit in a degradation without repeating 40 characters.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// fitPatchToBudget keeps as many of patch's lines as the page's remaining budget
// allows (and never more than HistoryMaxPatchLines). It returns the kept lines and the
// page's new byte count. The caller states the cut in `degradations`; the page's own
// `cut` is set by the caller when its budget is reached.
func fitPatchToBudget(patch []string, used int) ([]string, int) {
	room := HistoryMaxBytes - used
	var kept []string
	for _, line := range patch {
		if len(kept) >= HistoryMaxPatchLines || len(line)+1 > room {
			break
		}
		room -= len(line) + 1
		kept = append(kept, line)
	}
	return kept, HistoryMaxBytes - room
}

// historyCommitBytes is the page bytes one commit's record costs (its patch included).
func historyCommitBytes(c HistoryCommit) int {
	n := len(c.SHA) + len(c.Author) + len(c.Date) + len(c.Subject) + 32
	for _, p := range c.Paths {
		n += len(p) + 4
	}
	for _, l := range c.Diff {
		n += len(l) + 4
	}
	return n
}

// secretRefusalNote is the page degradation that states secret paths were withheld.
func secretRefusalNote(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	shown := paths
	if len(shown) > 3 {
		shown = shown[:3]
	}
	more := ""
	if len(paths) > len(shown) {
		more = fmt.Sprintf(" and %d more", len(paths)-len(shown))
	}
	return fmt.Sprintf("secret paths were withheld from the patch: %s%s", strings.Join(shown, ", "), more)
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
	switch normalisePickaxe(req.Pickaxe) {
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

// historyFilesBytes is the stdout bound of one commit's file-list child.
const historyFilesBytes = 256 << 10

// historyPatchBytes is the stdout bound of one commit's patch child.
const historyPatchBytes = 1 << 20

// commitFiles lists the files one commit changed, bounded. A secret path is never
// listed, as the search and revision reads never read one. The second return is true
// when the list was cut at HistoryMaxFiles, the third when the child's output was
// clipped at its byte cap.
func commitFiles(ctx context.Context, root, sha string) ([]string, bool, bool, error) {
	args := []string{"show", "--no-color", "--no-ext-diff", "--name-only", "--format=", "-z", sha}
	out, clipped, stderr, err := runGitStream(ctx, root, args, historyFilesBytes)
	if err != nil {
		return nil, false, false, historyGitError("git show", err, stderr)
	}
	var files []string
	for _, rec := range strings.Split(string(out), "\x00") {
		rec = strings.TrimSpace(rec)
		if rec == "" || redact.IsSecretPath(rec) {
			continue
		}
		files = append(files, rec)
	}
	cut := len(files) > HistoryMaxFiles
	if cut {
		files = files[:HistoryMaxFiles]
	}
	return files, cut, clipped, nil
}

// commitDiff is one commit's patch cut to HistoryMaxPatchLines lines, the files it
// touched, whether the child was clipped, whether the line cap cut it, and any secret
// paths whose patch was withheld. A secret file's `diff --git` header and every hunk
// line under it are dropped, and its path is left out of the file list: the patch of a
// `.env` or a key file is never returned.
func commitDiff(ctx context.Context, root, sha string) (files, lines []string, clipped, lineCut bool, secrets []string, err error) {
	// `-m --first-parent` prints a merge commit's patch against its first parent (a
	// merge otherwise prints none), and `--no-renames` keeps one file per hunk.
	args := []string{"show", "--no-color", "--no-ext-diff", "--no-textconv", "--format=", "-U0",
		"-m", "--first-parent", "--no-renames", "--src-prefix=a/", "--dst-prefix=b/", sha}
	out, clipped, stderr, err := runGitStream(ctx, root, args, historyPatchBytes)
	if err != nil {
		return nil, nil, false, false, nil, historyGitError("git show", err, stderr)
	}
	var kept []string
	withholding := false
	seenSecret := map[string]bool{}
	for _, raw := range strings.Split(string(out), "\n") {
		if rest, ok := strings.CutPrefix(raw, "diff --git "); ok {
			path, secret := diffHeaderPath(rest)
			withholding = secret
			if secret {
				if path != "" && !seenSecret[path] {
					seenSecret[path] = true
					secrets = append(secrets, path)
				}
				continue
			}
			if path != "" && len(files) < HistoryMaxFiles {
				files = append(files, path)
			}
			kept = append(kept, raw)
			continue
		}
		if withholding {
			// the header, index line, ---/+++ lines and hunks of a secret file
			continue
		}
		if len(kept) >= HistoryMaxPatchLines {
			lineCut = true
			break
		}
		kept = append(kept, raw)
	}
	return files, kept, clipped, lineCut, secrets, nil
}

// diffHeaderPath reads the path from a `diff --git a/<path> b/<path>` header. With
// --no-renames both sides are the same file, so the last ` b/` separator names it. A
// path Git still quotes (quotePath is pinned off for these children, so this is only
// a control-character name) is left empty and its hunks are withheld: an unreadable
// name is not guessed.
func diffHeaderPath(rest string) (path string, secret bool) {
	idx := strings.LastIndex(rest, " b/")
	if idx < 0 {
		return "", false
	}
	p := rest[idx+3:]
	if strings.HasPrefix(p, "\"") || strings.ContainsRune(p, '"') {
		return "", false
	}
	return p, redact.IsSecretPath(p)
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
// returning the bytes, whether the cap clipped them, and Git's bounded stderr. Every
// `GIT_*` and `XMUSTARD_*` variable is scrubbed and the policy pins are set, as the
// diff review's own children are, so a token or a repository hook never reaches it.
// `core.quotePath=false` is pinned last so a non-ASCII path is returned as UTF-8
// rather than `\NNN`-quoted (the review flags keep quoting for the attestation
// digests; these children never feed a digest).
func runGitStream(ctx context.Context, root string, args []string, cap int) ([]byte, bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, historyTimeout)
	defer cancel()
	var buf bytes.Buffer
	var mu sync.Mutex
	clipped := false
	limited := &cappedWriter{buf: &buf, cap: cap, mu: &mu, clipped: &clipped}
	full := append([]string{"-c", "core.quotePath=false"}, args...)
	cmd := gitdiff.Command(ctx, root, full...)
	cmd.Stdout = limited
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if buf.Len() == 0 {
			return nil, false, stderr.String(), fmt.Errorf("git %s: %w", args[0], err)
		}
	}
	return buf.Bytes(), clipped, stderr.String(), nil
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
	out, _, _, err := runGitStream(ctx, root, args, HistoryMaxBytes)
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
