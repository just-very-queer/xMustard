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
//
// Admission and isolation. Every child is admitted through `budget.Children` (the same
// helper-child slot ast-grep and the core bridge take) and runs as the leader of its own
// process group, killed as a group when the call returns, so a Git child that spawns a
// descendant (a pager it inherited from configuration, a hook Git should not run) cannot
// outlive the answer or escape the daemon's process bound. `InvalidatingCommits` is
// called once per stale memory path from `TaskSearch`, so it is admitted the same way:
// N concurrent history pages queue on the same slot pool instead of running N x 51
// unadmitted processes.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"xmustard/api-go/internal/budget"
	"xmustard/api-go/internal/gitdiff"
	"xmustard/api-go/internal/redact"
	"xmustard/api-go/internal/rustcore"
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

// historyPathSpecsAreRepoRelative refuses a pathspec that escapes the workspace, names
// a secret path or carries pathspec magic before Git sees it: an absolute path, a `..`
// step or a scheme would read another tree, and a secret path is the one class of path a
// content pickaxe must never be pointed at. It is a guard, not a tidy-up.
//
// Pathspec magic is refused outright. Git reads `:(top)` and `:/` as "match from the
// repository's top level whatever the caller's cwd", and `:(glob)`, `:(icase)`,
// `:(exclude)` and their short forms as declaring a pathspec rather than a path. A
// caller's own `:(exclude)` would be applied after every include, so it can narrow the
// reach of the secret exclusions this page appends (the exclusions stop matching a
// removed pattern), and `:(top)` decouples the path from the root the caller validated.
// Refusing the whole form is the only guard whose meaning does not depend on how Git
// compiles the rest. The secret check below still strips a magic prefix first, so a
// path that survives a future relaxation (or is constructed with magic inside it) is
// checked as the path it names.
func historyPathSpecsAreRepoRelative(r HistoryRequest) error {
	for _, p := range historyPaths(r) {
		// the secret check reads the path the magic applies to, so `:(icase).env` is
		// refused as the secret path it names rather than only as unimplemented magic
		if redact.IsSecretPath(stripPathspecMagic(p)) {
			return fmt.Errorf("path %q is a secret path and is never searched: %w", p, ErrInvalidInput)
		}
		if strings.HasPrefix(p, ":") {
			return fmt.Errorf("path %q uses Git pathspec magic, which is not accepted: %w", p, ErrInvalidInput)
		}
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

// stripPathspecMagic removes a leading Git pathspec magic prefix — the long form
// `:(magic,...)` and the short forms `:/`, `:!`, `:^`, `::` — so the secret-path check
// reads the path the magic applies to rather than the magic itself: `:(icase).env` names
// `.env`, and a check on the raw string would not see it. A string with no magic is
// returned unchanged; one this cannot parse (an unterminated long form) is returned
// unchanged, and the caller refuses it as magic anyway.
func stripPathspecMagic(p string) string {
	rest, ok := strings.CutPrefix(p, ":")
	if !ok {
		return p
	}
	if inner, long := strings.CutPrefix(rest, "("); long {
		if _, path, closed := strings.Cut(inner, ")"); closed {
			return path
		}
		return p
	}
	// a short form is one magic character followed by the path; `::` carries none at
	// all, and `:/` carries the top-level marker with an empty path
	if rest == "" || rest == ":" {
		return ""
	}
	return rest[1:]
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
	if normalisePickaxe(req.Pickaxe) != PickaxeMessage {
		page.Degradations = append(page.Degradations, pickaxeExclusionNote)
	}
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
			files, patch, childClipped, lineCut, secrets, redacted, err := commitDiff(ctx, root, c.SHA)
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
			if redacted > 0 {
				page.Degradations = append(page.Degradations, fmt.Sprintf(
					"commit %s: %d credential-shaped %s in its patch %s masked",
					shortSHA(c.SHA), redacted, plural(redacted, "value", "values"), plural(redacted, "was", "were")))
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
// pickaxe and filters, and the pathspec after `--`. A content pickaxe (`-S`/`-G`) always
// carries the secret-path exclusions: the pickaxe answers whether a string occurs in, or
// a regex matches, a changed line, so without them a caller could read a committed
// `.env` one character at a time from the answers (a commit or no commit), whatever the
// pathspec. The exclusions are appended after the caller's pathspecs, since Git applies
// every exclude pattern after every include.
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
	if normalisePickaxe(req.Pickaxe) != PickaxeMessage {
		paths = append(paths, secretExclusionPathspecs()...)
	}
	if len(paths) > 0 {
		args = append(args, "--")
		args = append(args, paths...)
	}
	return args
}

// pickaxeExclusionNote is the page degradation that states a content pickaxe was kept
// away from secret paths. It is a fact about the answer, not a warning: a commit whose
// only matching change lies in a secret path is not returned.
const pickaxeExclusionNote = "secret paths (.env, key files, .netrc) are excluded from a -S/-G pickaxe, so a commit whose only matching change is in one is not returned"

// secretExclusionPathspecs returns the `:(exclude,glob,icase)` pathspecs that exclude
// every path redact.IsSecretPath names, with the template exceptions
// (`.env.example`, `.env.sample`, `.env.template`) still readable. Git applies every
// exclude pattern after every include, in whatever order they are listed, so a template
// cannot be re-included next to an exclude that matches it: the wildcard pattern's
// exclusion is its complement — every name it matches except the templates.
//
// redact also folds a name's trailing dots and spaces before matching (a Windows rule its
// case-insensitive file systems need), so `.env ` and `.netrc.` are secret paths that
// Git's wildmatch does not reach from `.env` or `.netrc` alone. Each fixed name therefore
// also excludes its trailing-run forms, one pattern per length up to 8 characters: an
// exact length never swallows a template (`.env` + one character is `.env.`, not
// `.env.example`) or a longer sibling (`id_rsa.pub`). A secret DIRECTORY (`**/.ssh/**`)
// gets the same run variants for its own name. A run longer than 8 is the one uncovered
// case: a `.netrc` followed by nine spaces would fold to `.netrc` in redact and pass this
// exclusion. It is a recorded bound rather than an unbounded pattern, which would
// over-exclude a real sibling such as `id_rsa.pub`.
func secretExclusionPathspecs() []string {
	patterns, exceptions := redact.SecretPathPatterns()
	out := make([]string, 0, len(patterns)*(secretFoldRun+1))
	fold := func(base string) {
		for l := 1; l <= secretFoldRun; l++ {
			out = append(out, ":(exclude,glob,icase)"+base+strings.Repeat("[ .]", l))
		}
	}
	for _, p := range patterns {
		// `**/.ssh/**` excludes a directory's contents: its own name is the segment
		// before `/**`, and a trailing-run form of that name is a secret directory too,
		// so the variant keeps its own `/**` (`**/.ssh[ .]/**`) rather than reusing the
		// file-name `fold` below, which would swallow the separator.
		if dir, ok := strings.CutSuffix(p, "/**"); ok {
			out = append(out, ":(exclude,glob,icase)"+p)
			name := dir[strings.LastIndexByte(dir, '/')+1:]
			if !strings.Contains(name, "*") {
				for l := 1; l <= secretFoldRun; l++ {
					out = append(out, ":(exclude,glob,icase)"+dir+strings.Repeat("[ .]", l)+"/**")
				}
			}
			continue
		}
		name := p[strings.LastIndexByte(p, '/')+1:]
		if !strings.Contains(name, "*") {
			out = append(out, ":(exclude,glob,icase)"+p)
			fold(p)
			continue
		}
		// the templates the pattern's own file name makes an exception
		var exempt []string
		for _, e := range exceptions {
			en := e[strings.LastIndexByte(e, '/')+1:]
			if globNameMatches(name, en) {
				exempt = append(exempt, en)
			}
		}
		out = append(out, secretPatternComplement(p, name, exempt)...)
	}
	return out
}

// secretFoldRun is the longest trailing run of dots and spaces secretExclusionPathspecs
// covers for a fixed name (redact folds every length; this is the priced bound).
const secretFoldRun = 8

// secretPatternComplement is the exclusion of a wildcard pattern's names minus the
// templates. It handles the shape redact's table uses, a fixed prefix and one trailing
// `*`: a name of any length past the prefix matches, so every length is excluded, and
// the templates' own lengths are excluded by character-class complements instead.
func secretPatternComplement(pattern, name string, exempt []string) []string {
	fixed, wild := strings.CutSuffix(name, "*")
	if !wild || strings.Contains(fixed, "*") {
		// a shape this generator does not cover is excluded whole: over-excluding a
		// template is the safe direction, and the tables that could add one are
		// redact's, whose tests would need the generator widened.
		return []string{":(exclude,glob,icase)" + pattern}
	}
	prefix := ":(exclude,glob,icase)" + pattern[:len(pattern)-len(name)] + fixed
	byLength := map[int][]string{}
	maxLen := 0
	for _, e := range exempt {
		suffix := strings.TrimPrefix(e, fixed)
		byLength[len(suffix)] = append(byLength[len(suffix)], suffix)
		maxLen = max(maxLen, len(suffix))
	}
	out := []string{prefix}
	for l := 1; l <= maxLen; l++ {
		if words := byLength[l]; len(words) > 0 {
			out = append(out, secretSuffixComplement(prefix, words, l)...)
			continue
		}
		out = append(out, prefix+strings.Repeat("?", l))
	}
	// every name longer than the templates matches the pattern and is no template
	return append(out, prefix+strings.Repeat("?", maxLen+1)+"*")
}

// secretSuffixComplement returns the patterns that match every suffix of length l except
// the given ones, as the complement of a set of words: at each character, either the
// next character is not one the words take there (`[!abc]`), or it is and the rest is
// the complement of the words that take it.
func secretSuffixComplement(prefix string, words []string, l int) []string {
	if l == 0 {
		return nil
	}
	next := map[byte][]string{}
	for _, w := range words {
		next[w[0]] = append(next[w[0]], w[1:])
	}
	chars := make([]byte, 0, len(next))
	for c := range next {
		chars = append(chars, c)
	}
	slices.Sort(chars)
	out := []string{prefix + "[!" + string(chars) + "]" + strings.Repeat("?", l-1)}
	for _, c := range chars {
		out = append(out, secretSuffixComplement(prefix+string(c), next[c], l-1)...)
	}
	return out
}

// globNameMatches reports whether a file name matches a pattern in which `*` stands for
// any run of bytes within one name — redact's rule for the exceptions' own file names.
func globNameMatches(pattern, name string) bool {
	star := strings.IndexByte(pattern, '*')
	if star < 0 {
		return pattern == name
	}
	if !strings.HasPrefix(name, pattern[:star]) {
		return false
	}
	rest := pattern[star+1:]
	for i := star; i <= len(name); i++ {
		if globNameMatches(rest, name[i:]) {
			return true
		}
	}
	return false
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
//
// The lines it does keep are masked before they leave: a token committed into an
// ordinary source file (a `ghp_` in a fixture, an `AKIA` in a test) is exactly what
// `chunks::mask_secret_words` masks on the hybrid lane's snippets and what the history
// lane's secret-path rule does not reach, so `search mode=diff` would otherwise be the
// one lane that returns committed credentials in clear. Each kept hunk line goes through
// `redact.Default()` in `maskPatchLines` — deterministic, with no environment input — and
// the count of redactions is returned so the page can say so in `degradations` instead of
// hiding the edit. (`OutputRedactor` also knows the values of secret-named environment
// variables, but a committed credential is the finding here, and masking a process's own
// environment values would make the page depend on how the daemon was started.)
func commitDiff(ctx context.Context, root, sha string) (files, lines []string, clipped, lineCut bool, secrets []string, redacted int, err error) {
	// `-m --first-parent` prints a merge commit's patch against its first parent (a
	// merge otherwise prints none), and `--no-renames` keeps one file per hunk.
	args := []string{"show", "--no-color", "--no-ext-diff", "--no-textconv", "--format=", "-U0",
		"-m", "--first-parent", "--no-renames", "--src-prefix=a/", "--dst-prefix=b/", sha}
	out, clipped, stderr, err := runGitStream(ctx, root, args, historyPatchBytes)
	if err != nil {
		return nil, nil, false, false, nil, 0, historyGitError("git show", err, stderr)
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
	return files, maskPatchLines(kept, &redacted), clipped, lineCut, secrets, redacted, nil
}

// maskPatchLines masks credentials in kept hunk content and counts the values it
// masked, so a committed credential in an ordinary file is masked on its way out of
// `mode=diff`.
//
// A hunk is scanned per side, not per line: the new side (context and added lines)
// and the old side (context and removed lines) are each joined back into the text the
// file held, so a value that spans lines — a PEM private key committed as
// certs/server.key, which the secret-path table does not name — is found the way the
// redactor finds it in a file. Scanning one line at a time could not: the BEGIN line
// alone has no body, and the body lines have no BEGIN. Each finding's byte range is
// then masked inside the lines it covers, each covered part replaced by the rule's
// marker, so every line keeps its place and its `+`, `-` or space prefix. A value in a
// context line is on both sides and is counted once.
//
// Only hunk content is touched. The `diff --git`, `index`, mode, rename and `---`/`+++`
// lines name paths, which the secret-path rule already governs, and redacting a name
// would make the header disagree with the file list. Whether a line is content is read
// from the stream's own structure — a `diff --git` header starts a file, `@@` starts a
// hunk, and past it a line beginning with `-`, `+` or ` ` is content (a `\` marker is
// neither side's text) — rather than from its prefix alone, because a hunk can add a
// line that itself begins with `+++ `.
func maskPatchLines(lines []string, count *int) []string {
	if len(lines) == 0 {
		return lines
	}
	r := redact.Default()
	inHunk := false
	var hunk []int // indices of the current hunk's content lines
	flush := func() {
		maskHunk(r, lines, hunk, count)
		hunk = hunk[:0]
	}
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			flush()
			inHunk = false
			continue
		case strings.HasPrefix(line, "@@ "):
			flush()
			inHunk = true
			continue
		}
		if !inHunk || line == "" {
			continue
		}
		switch line[0] {
		case ' ', '+', '-':
			hunk = append(hunk, i)
		}
	}
	flush()
	return lines
}

// maskSpan is a byte range [from, to) of one line's content (the text after its
// prefix) and the rule that matched it.
type maskSpan struct {
	from, to int
	rule     string
}

// maskHunk masks the findings of one hunk's two sides in place; idx lists the hunk's
// content lines in order.
func maskHunk(r *redact.Redactor, lines []string, idx []int, count *int) {
	if len(idx) == 0 {
		return
	}
	spans := map[int][]maskSpan{}
	seen := map[[2]int]bool{} // (line, column) where a finding starts, so a context-line value counts once
	for _, side := range []byte{'+', '-'} {
		var members []int
		var text strings.Builder
		var starts []int
		for _, i := range idx {
			if c := lines[i][0]; c != ' ' && c != side {
				continue
			}
			if len(members) > 0 {
				text.WriteByte('\n')
			}
			starts = append(starts, text.Len())
			members = append(members, i)
			text.WriteString(lines[i][1:])
		}
		if len(members) == 0 {
			continue
		}
		for _, f := range r.Findings(text.String()) {
			end := f.Offset + f.Length
			first := true
			for k, i := range members {
				lineFrom := starts[k]
				lineTo := lineFrom + len(lines[i]) - 1
				from, to := max(f.Offset, lineFrom), min(end, lineTo)
				if from >= to {
					continue
				}
				if first {
					first = false
					key := [2]int{i, from - lineFrom}
					if !seen[key] {
						seen[key] = true
						*count++
					}
				}
				spans[i] = append(spans[i], maskSpan{from - lineFrom, to - lineFrom, f.Rule})
			}
		}
	}
	for i, ss := range spans {
		lines[i] = lines[i][:1] + applyMaskSpans(lines[i][1:], ss)
	}
}

// applyMaskSpans replaces each span of content with its rule's marker. Overlapping or
// touching spans (one value found from both sides of a context line, or two rules on
// one value) merge into one marker, named by the first span's rule.
func applyMaskSpans(content string, ss []maskSpan) string {
	slices.SortFunc(ss, func(a, b maskSpan) int { return a.from - b.from })
	var out strings.Builder
	pos := 0
	for k := 0; k < len(ss); {
		from, to, rule := ss[k].from, ss[k].to, ss[k].rule
		for k++; k < len(ss) && ss[k].from <= to; k++ {
			to = max(to, ss[k].to)
		}
		out.WriteString(content[pos:from])
		out.WriteString(redact.Marker(rule))
		pos = to
	}
	out.WriteString(content[pos:])
	return out.String()
}

// diffHeaderPath reads the path from a `diff --git a/<path> b/<path>` header. With
// --no-renames both sides are the same file, so the last ` b/` separator names it. A
// path Git still quotes (a name holding `"`, a backslash or a control character, since
// core.quotePath=false unquotes non-ASCII only) is returned empty WITH secret=true: an
// unreadable name cannot be checked, so its header and hunks are withheld and it is
// counted as a secret rather than guessed at or shown.
func diffHeaderPath(rest string) (path string, secret bool) {
	idx := strings.LastIndex(rest, " b/")
	if idx < 0 {
		return "", true
	}
	p := rest[idx+3:]
	if strings.HasPrefix(p, "\"") || strings.ContainsRune(p, '"') {
		return "", true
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
// returning the bytes, whether the cap clipped them, Git's bounded stderr (4 KiB), and
// an error when the child failed. Every `GIT_*` and `XMUSTARD_*` variable is scrubbed
// and the policy pins are set, as the diff review's own children are, so a token or a
// repository hook never reaches it. `core.quotePath=false` is pinned last so a non-ASCII
// path is returned as UTF-8 rather than `\NNN`-quoted (the review flags keep quoting for
// the attestation digests; these children never feed a digest).
//
// The child is admitted before it starts (one `budget.Children` slot, the same pool
// ast-grep and the core bridge take; a refused or expired wait is returned as
// `budget.ErrOverloaded`/the context's error, which the route answers as 503), and it
// runs as the leader of its own process group: whatever it spawns (a pager or a hook a
// repository's configuration would have run, though the policy pins those off, or a
// subprocess of a future child) is killed with it when the call returns, and it is
// tracked for shutdown like every other helper child. Without that, a descendant that
// inherited stdout would keep `cmd.Wait` past `historyTimeout` (Go's `WaitDelay` closes
// the pipes, but the descendant survives the answer and is invisible to the budget
// gate).
//
// A non-zero exit is an error even when the child printed something: a child killed at
// the timeout after streaming part of its output is a clipped child, not a complete
// answer, and the caller states that rather than reporting a prefix as the page.
func runGitStream(ctx context.Context, root string, args []string, cap int) ([]byte, bool, string, error) {
	release, err := budget.Children.Acquire(ctx)
	if err != nil {
		return nil, false, "", err
	}
	defer release()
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
	cmd.Stderr = &boundedWriter{buf: &stderr, max: 4 << 10}
	// the child is a process-group leader and cancellation kills the whole group.
	// IsolateProcessTree needs a command built by exec.CommandContext (it replaces
	// Cancel), which gitdiff.Command is.
	rustcore.IsolateProcessTree(cmd)
	if err := cmd.Start(); err != nil {
		return nil, false, "", fmt.Errorf("git %s: %w", args[0], err)
	}
	noteGitSpawn()
	untrack := rustcore.TrackChild(cmd)
	runErr := cmd.Wait()
	untrack()
	// reap any descendant the child left in its group, on exit as on timeout: the
	// owned tree ends with the call
	rustcore.KillProcessTree(cmd)
	if runErr != nil {
		return buf.Bytes(), clipped, stderr.String(), fmt.Errorf("git %s: %w", args[0], runErr)
	}
	return buf.Bytes(), clipped, stderr.String(), nil
}

// boundedWriter keeps the first `max` bytes written and drops the rest. It is the
// history children's stderr bound: a child's diagnosis is read within 4 KiB, and a
// failing child that floods its stderr never grows the page's heap.
type boundedWriter struct {
	buf *bytes.Buffer
	max int
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room > 0 {
		_, _ = w.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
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
