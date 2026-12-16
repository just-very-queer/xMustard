package workspaceops

// Task-shaped retrieval (WS-52, PAR-RET-07): `search mode=task` decomposes a
// multi-sentence task into stack frames (C-FRAMES.1, task_frames.go), identifiers, path
// hints, concepts and the memories that name paths, then returns at most `limit`
// ranges, each with a `why`. The decomposition is
// deterministic (no model): an identifier is a declaration-shaped token the code index
// answers by name, a path hint is a token shaped like a path that a file answers, a
// concept is the words that land in the ranked lanes, and a memory is a served entry
// whose anchors name one of the task's paths or identifiers.
//
// The answer names every range with the lane that produced it and the words that
// matched, so a caller can weigh a range without re-reading the task. A range's
// `why` never claims the match is exhaustive: `hybrid` is a ranking, not a proof.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"xmustard/api-go/internal/rustcore"
)

// The task search's bounds.
const (
	// TaskMaxIdentifiers is the most identifier-shaped tokens one task decomposes to.
	TaskMaxIdentifiers = 8
	// TaskMaxPaths is the most path-shaped tokens one task decomposes to.
	TaskMaxPaths = 4
	// TaskMaxConcepts is the most concept words one task decomposes to.
	TaskMaxConcepts = 12
	// TaskMaxRanges is the most ranges one task search returns (limit is capped here).
	TaskMaxRanges = 10
	// TaskDefaultLimit is the page mode=task answers when the caller sets no limit.
	// The tool doc advertises this default, and the route reads it, so the two agree.
	TaskDefaultLimit = 5
	// TaskMaxQueryBytes bounds one task query: mode=task's public `q` limit. It was
	// 2048 bytes until C-FRAMES.1 raised it to 16 KiB so a pasted traceback fits; it is
	// kept at or under the frame parser's scan bound (evidence.MaxFrameScanBytes, checked
	// by a test), so an accepted query is parsed whole.
	TaskMaxQueryBytes = 16 << 10
	// TaskMaxMemories is the most memories one range attaches.
	TaskMaxMemories = 3
)

// identifierShape matches a declaration-shaped token: a dotted or underscored name of
// two or more segments, an exported CamelCase name, or a backticked name. It is
// deliberately conservative: a lowercase English word is a concept, not an identifier.
var identifierShape = regexp.MustCompile(`^` + "`?" + `(?:[A-Z][A-Za-z0-9]*|[a-z][a-z0-9]*_[a-z0-9_]+|[A-Za-z][A-Za-z0-9]*(?:\.[A-Za-z][A-Za-z0-9]*)+|[a-z][A-Za-z0-9]*[A-Z][A-Za-z0-9]*)` + "`?" + `$`)

// pathShape matches a token shaped like a repository path: a slash-namespaced path, or
// a dotted name whose suffix is a known file extension. The extension set is what tells
// `src/lib.rs` (a path) from `server.port` (a member identifier), which the pattern alone
// cannot: both are `word.word`.
var pathShape = regexp.MustCompile(`^(?:[A-Za-z0-9_.-]+/)+[A-Za-z0-9_.-]+$`)

// fileExtensions is the set of suffixes a dotted token needs to be a path hint rather
// than a member identifier. It is deliberately a table, not a heuristic: `go`, `rs`,
// `ts`, `md` and their neighbours are files; a new one is added here.
var fileExtensions = map[string]bool{
	"go": true, "rs": true, "ts": true, "tsx": true, "js": true, "jsx": true, "mjs": true,
	"cjs": true, "py": true, "java": true, "kt": true, "kts": true, "swift": true,
	"c": true, "h": true, "cc": true, "cpp": true, "hpp": true, "cs": true, "rb": true,
	"php": true, "sh": true, "bash": true, "zsh": true, "sql": true, "json": true,
	"jsonc": true, "yaml": true, "yml": true, "toml": true, "ini": true, "cfg": true,
	"md": true, "mdx": true, "txt": true, "html": true, "css": true, "scss": true,
	"proto": true, "lock": true, "golden": true, "jsonl": true, "csv": true,
}

// pathHint reports whether tok names a path: a slash-namespaced token, or a dotted token
// whose suffix is a known file extension.
func pathHint(tok string) bool {
	if pathShape.MatchString(tok) {
		return true
	}
	dot := strings.LastIndex(tok, ".")
	if dot <= 0 || dot == len(tok)-1 {
		return false
	}
	// a dotted token has two or more segments by construction here, so the extension
	// alone decides it
	return fileExtensions[strings.ToLower(tok[dot+1:])]
}

// TaskDecomposition is what one task decomposed to.
type TaskDecomposition struct {
	Identifiers []string `json:"identifiers"`
	Paths       []string `json:"paths"`
	Concepts    []string `json:"concepts"`
	// Frames are the task's stack frames (C-FRAMES.1), each with what it resolved to;
	// ExternalFrames counts the frames dropped as outside the repository (installed
	// packages, toolchain sources). Both are absent for a task without a frame.
	Frames         []TaskFrame `json:"frames,omitempty"`
	ExternalFrames int         `json:"external_frames,omitempty"`
	// Tokens is the raw set in first-appearance order, for callers that want the whole
	// decomposition rather than the three buckets.
	Tokens []string `json:"tokens"`
}

// TaskRange is one range a task search returns.
type TaskRange struct {
	// Kind is `symbol`, `file` or `memory`: where the range came from.
	Kind string `json:"kind"`
	// Path and Lines locate the range; Line is the first line and Lines its extent.
	Path  string `json:"path"`
	Lines []int  `json:"lines,omitempty"`
	// Name is the symbol's name path, when the range is a symbol.
	Name string `json:"name,omitempty"`
	// Why says why this range is relevant: the lane, and the task's words that matched.
	Why string `json:"why"`
	// Lanes names the lanes that produced it (`frame`, `identifier`, `path`, `concept`).
	Lanes []string `json:"lanes"`
	// Memories are the served memories that name the range's path, bounded.
	Memories []TaskMemory `json:"memories,omitempty"`
}

// TaskMemory is a memory a task range attaches. A stale memory also carries the
// commits that touched the range's path (PAR-RET-08: the invalidating-commit
// attachment inside a search result), newest first, so an agent reading the memory
// learns what changed under it without a second call.
type TaskMemory struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	Trust string `json:"trust,omitempty"`
	Stale string `json:"stale,omitempty"`
	// InvalidatedBy is the commits that touched the range's path, when the memory is
	// stale. Bounded to three and best-effort: a Git failure leaves it empty.
	InvalidatedBy []InvalidationCommits `json:"invalidated_by,omitempty"`
}

// TaskAnswer is one `search mode=task` answer.
type TaskAnswer struct {
	WorkspaceID   string            `json:"workspace_id"`
	Query         string            `json:"query"`
	Decomposition TaskDecomposition `json:"decomposition"`
	Ranges        []TaskRange       `json:"ranges"`
	Total         int               `json:"total"`
	Omitted       int               `json:"omitted"`
	Degradations  []string          `json:"degradations,omitempty"`
	GeneratedAt   string            `json:"generated_at"`
}

// tokenStopWords are the words a task decomposition drops: English function words and
// the task's own framing verbs, which rank nothing.
var tokenStopWords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "but": true, "if": true,
	"then": true, "so": true, "of": true, "to": true, "in": true, "on": true, "at": true,
	"for": true, "with": true, "by": true, "from": true, "into": true, "as": true,
	"is": true, "are": true, "was": true, "were": true, "be": true, "been": true,
	"this": true, "that": true, "these": true, "those": true, "it": true, "its": true,
	"we": true, "i": true, "you": true, "they": true, "he": true, "she": true,
	"should": true, "must": true, "can": true, "could": true, "would": true, "will": true,
	"need": true, "needs": true, "make": true, "makes": true, "add": true, "adds": true,
	"fix": true, "fixes": true, "find": true, "finds": true, "where": true, "what": true,
	"how": true, "why": true, "when": true, "which": true, "who": true, "not": true,
	"do": true, "does": true, "did": true, "than": true, "too": true, "very": true,
	"please": true, "also": true, "just": true, "only": true, "all": true, "any": true,
}

// DecomposeTask splits a task into identifiers, paths, concepts and the raw token set,
// deterministically. A token is an identifier when it is declaration-shaped and not a
// path; a path when it is path-shaped; a concept otherwise, lowercased and de-duplicated
// and dropped when it is a stop word or shorter than three characters. Each bucket is
// bounded (`TaskMaxIdentifiers`, `TaskMaxPaths`, `TaskMaxConcepts`).
func DecomposeTask(task string) TaskDecomposition {
	fields := strings.FieldsFunc(task, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', ',', ';', ':', '(', ')', '[', ']', '{', '}', '"', '\'', '?', '!':
			return true
		}
		return false
	})
	d := TaskDecomposition{Identifiers: []string{}, Paths: []string{}, Concepts: []string{}, Tokens: []string{}}
	seenIdent := map[string]bool{}
	seenPath := map[string]bool{}
	seenConcept := map[string]bool{}
	seenToken := map[string]bool{}
	for _, f := range fields {
		tok := strings.Trim(f, "`.,")
		if tok == "" || seenToken[tok] {
			continue
		}
		seenToken[tok] = true
		d.Tokens = append(d.Tokens, tok)
		switch {
		case pathHint(tok):
			if len(d.Paths) < TaskMaxPaths && !seenPath[tok] {
				seenPath[tok] = true
				d.Paths = append(d.Paths, tok)
			}
		case identifierShape.MatchString(tok):
			if len(d.Identifiers) < TaskMaxIdentifiers && !seenIdent[tok] {
				seenIdent[tok] = true
				d.Identifiers = append(d.Identifiers, tok)
			}
		default:
			lower := strings.ToLower(tok)
			if len(lower) < 3 || tokenStopWords[lower] || seenConcept[lower] {
				continue
			}
			if len(d.Concepts) < TaskMaxConcepts {
				seenConcept[lower] = true
				d.Concepts = append(d.Concepts, lower)
			}
		}
	}
	return d
}

// TaskSearch runs the deterministic task decomposition and returns at most `limit`
// ranges. A range is the symbol a stack frame of the task resolves to (frame lane), a
// symbol the task names (identifier lane), a file a path hint names (path lane), or a
// ranked search hit for the concepts (concept lane). `pathGlob`
// scopes every lane (PAR-RET-07's directory scoping). Every served memory that names a
// range's path is attached, and each range's `why` states its lane and the matched
// words.
func TaskSearch(ctx context.Context, dataDir, workspaceID string, task string, limit int, rev, pathGlob string) (*TaskAnswer, error) {
	if strings.TrimSpace(task) == "" {
		return nil, fmt.Errorf("q is required for mode=task: %w", ErrInvalidInput)
	}
	if len(task) > TaskMaxQueryBytes {
		return nil, fmt.Errorf("q is longer than %d bytes: %w", TaskMaxQueryBytes, ErrInvalidInput)
	}
	if len(pathGlob) > maxSearchPathGlobLen {
		return nil, fmt.Errorf("path_glob is longer than %d bytes: %w", maxSearchPathGlobLen, ErrInvalidInput)
	}
	if rev != "" {
		// a revision read of a task decomposition would need the index at a commit; the
		// index describes the working tree, so refuse rather than answer a mixed page
		return nil, fmt.Errorf("mode=task does not take rev= (the index describes the working tree): %w", ErrInvalidInput)
	}
	if limit <= 0 {
		limit = TaskDefaultLimit
	}
	if limit > TaskMaxRanges {
		// refuse rather than clamp: the doc and the route advertise 1 to 10, and a page
		// silently short of the limit the caller asked for hides that it was not honoured
		return nil, fmt.Errorf("limit is %d; mode=task takes 1 to %d: %w", limit, TaskMaxRanges, ErrInvalidInput)
	}
	d := DecomposeTask(task)
	ans := &TaskAnswer{
		WorkspaceID:   workspaceID,
		Query:         task,
		Decomposition: d,
		Ranges:        []TaskRange{},
		GeneratedAt:   nowUTC(),
	}
	root, _, err := resolveChangeRootCtx(ctx, dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	// The path and identifier lanes apply path_glob exactly as the concept lane's search
	// does, so a directory-scoped task never answers a range outside it.
	admit := taskPathAdmitter(pathGlob)
	// The frame lane (C-FRAMES.1): a pasted traceback's frames resolved to indexed
	// symbols, each trace's innermost repository frame first. It runs ahead of the
	// identifier lane, and the first-lane-wins de-duplication below keeps its why.
	frameRanges, frames, external, frameDegr := taskFrameLane(ctx, root, workspaceID, task, limit, admit)
	ans.Decomposition.Frames, ans.Decomposition.ExternalFrames = frames, external
	ans.Degradations = append(ans.Degradations, frameDegr...)
	ans.Ranges = append(ans.Ranges, frameRanges...)
	// The identifier lane: each identifier's own name-path lookup, one symbol per
	// identifier, so a task naming three functions yields three ranges even when the
	// concept lane ranks a common word above them. find-symbol answers only from the code
	// index, so the lane brings it to the repository identity first, as SymbolSearchCtx
	// does (the concept lane's search waits for the same refresh). The lookup takes
	// path_glob itself, so the top match is ranked inside the scope rather than dropped
	// after it; admit stays as a second guard.
	var read codeIndexRead
	if len(d.Identifiers) > 0 {
		read = taskEnsureCodeIndex(ctx, root)
	}
	// unanswered groups the identifiers the core could not look up by the reason it
	// gave (the code index not at this read's identity, for one), so the page names
	// them once instead of reading as "no such declaration"
	var unansweredWhy []string
	unanswered := map[string][]string{}
	for _, id := range d.Identifiers {
		if len(ans.Ranges) >= limit {
			break
		}
		found, res, ferr := taskSymbolRange(ctx, root, workspaceID, read, id, pathGlob)
		if ferr != nil {
			// report the failure rather than dropping it silently, as the concept lane does
			ans.Degradations = append(ans.Degradations, fmt.Sprintf("identifier `%s`: its symbol lookup failed: %v", id, ferr))
			continue
		}
		if found == nil {
			for _, why := range res.Degradations {
				if _, seen := unanswered[why]; !seen {
					unansweredWhy = append(unansweredWhy, why)
				}
				unanswered[why] = append(unanswered[why], "`"+id+"`")
			}
			continue
		}
		for _, why := range res.Degradations {
			ans.Degradations = append(ans.Degradations, fmt.Sprintf("identifier `%s`: %s", id, why))
		}
		if !admit(found.Path) {
			continue
		}
		ans.Ranges = append(ans.Ranges, *found)
	}
	for _, why := range unansweredWhy {
		ans.Degradations = append(ans.Degradations, fmt.Sprintf(
			"identifier lane: %s answered no declaration: %s", strings.Join(unanswered[why], ", "), why))
	}
	// The path lane: each path hint a file answers, one range per path.
	for _, p := range d.Paths {
		if len(ans.Ranges) >= limit {
			break
		}
		if !admit(p) {
			continue
		}
		found := taskFileRange(root, p)
		if found == nil {
			continue
		}
		ans.Ranges = append(ans.Ranges, *found)
	}
	// The concept lane: one ranked search of the concept words, its top hits as ranges,
	// so a task naming no identifier or path still answers.
	if len(ans.Ranges) < limit && len(d.Concepts) > 0 {
		conceptRanges, derr := taskConceptRanges(ctx, dataDir, workspaceID, d.Concepts, pathGlob, limit-len(ans.Ranges))
		if derr != nil {
			ans.Degradations = append(ans.Degradations, "concept lane unavailable: "+derr.Error())
		}
		ans.Ranges = append(ans.Ranges, conceptRanges...)
	}
	// De-duplicate ranges by kind+path+line, then attach the memories that name each
	// range's path.
	ans.Ranges = dedupeTaskRanges(ans.Ranges)
	if len(ans.Ranges) > limit {
		ans.Omitted = len(ans.Ranges) - limit
		ans.Ranges = ans.Ranges[:limit]
	}
	ans.Total = len(ans.Ranges) + ans.Omitted
	// A stale memory's invalidating commits come from Git through the helper-child
	// pool, one call per path, each of which may wait for a slot. They share one
	// bounded budget per answer, so a busy pool costs the page at most
	// taskStaleCommitsBudget instead of a pool wait per path; what the budget cuts is
	// named in degradations.
	staleCtx, cancelStale := context.WithTimeout(ctx, taskStaleCommitsBudget)
	defer cancelStale()
	staleCut := false
	for i := range ans.Ranges {
		paths := []string{ans.Ranges[i].Path}
		key, v := anchoredMemories(ctx, dataDir, workspaceID, "", ans.Ranges[i].Name, paths)
		if key != "memories" {
			continue
		}
		// The compact recall entry carries the memory's own anchored paths; a stale
		// memory's invalidating commits are the ones that touched ITS paths, not the
		// search range's path.
		entries := taskMemoryEntries(v)
		ans.Ranges[i].Memories = make([]TaskMemory, 0, min(len(entries), TaskMaxMemories))
		for _, e := range entries {
			if len(ans.Ranges[i].Memories) >= TaskMaxMemories {
				break
			}
			m := taskMemoryFromEntry(e)
			if m.ID == "" {
				continue
			}
			if m.Stale != "" {
				m.InvalidatedBy = stalePathsCommits(staleCtx, root, e.paths)
				if staleCtx.Err() != nil && ctx.Err() == nil {
					staleCut = true
				}
			}
			ans.Ranges[i].Memories = append(ans.Ranges[i].Memories, m)
		}
	}
	if staleCut {
		ans.Degradations = append(ans.Degradations, fmt.Sprintf(
			"invalidating commits for stale memories were cut at the %s budget; a stale memory may list fewer than touched its paths",
			taskStaleCommitsBudget))
	}
	return ans, nil
}

// taskStaleCommitsBudget bounds, per answer, the time spent listing stale memories'
// invalidating commits (see TaskSearch).
const taskStaleCommitsBudget = 3 * time.Second

// taskMemoryEntry is a compact recall row the task answer reads: the identifiable
// fields and the memory's own anchored paths.
type taskMemoryEntry struct {
	id, title, trust string
	stale            bool
	paths            []string
}

// taskMemoryEntries decodes the compact recall-v list into the fields the task answer
// reads. A field the renderer does not carry is left empty rather than guessed.
func taskMemoryEntries(v any) []taskMemoryEntry {
	var rows []map[string]any
	if b, err := json.Marshal(v); err != nil || json.Unmarshal(b, &rows) != nil {
		return nil
	}
	out := make([]taskMemoryEntry, 0, len(rows))
	for _, row := range rows {
		e := taskMemoryEntry{}
		e.id, _ = row["id"].(string)
		e.title, _ = row["title"].(string)
		e.trust, _ = row["trust"].(string)
		if stale, ok := row["stale"].(bool); ok {
			e.stale = stale
		}
		if raw, ok := row["paths"].([]any); ok {
			for _, p := range raw {
				if s, ok := p.(string); ok && s != "" {
					e.paths = append(e.paths, s)
				}
			}
		}
		out = append(out, e)
	}
	return out
}

// taskMemoryFromEntry turns one decoded compact row into the task answer's envelope.
func taskMemoryFromEntry(e taskMemoryEntry) TaskMemory {
	m := TaskMemory{ID: e.id, Title: e.title, Trust: e.trust}
	if e.stale {
		m.Stale = "stale"
	}
	return m
}

// taskPathAdmitter compiles path_glob (Git's own glob syntax, `**` crossing
// directories) and answers whether a repo-relative path is admitted. An empty glob
// admits every path.
func taskPathAdmitter(glob string) func(string) bool {
	if glob == "" {
		return func(string) bool { return true }
	}
	re, err := regexp.Compile(taskGlobRegexp(glob))
	if err != nil {
		return func(string) bool { return true }
	}
	return re.MatchString
}

// taskSymbolAnswer is the top match a symbol lookup returns for one identifier. Tests
// replace taskSymbolLookup so the identifier lane answers without a core.
type taskSymbolAnswer struct {
	Path     string
	NamePath string
	Name     string
	Kind     string
	Line     int
	Lines    []int
}

// taskSymbolLookupResult is one identifier's lookup: its top match (nil for none), how
// many declarations the core matched, whether they name more than one symbol, and the
// core's degradations. A nil Top with degradations is a lookup the core could not
// answer (the code index not at this read's identity, for one), not a missing name.
type taskSymbolLookupResult struct {
	Top          *taskSymbolAnswer
	Total        int
	Ambiguous    bool
	Degradations []string
}

// taskSymbolLookup is the identifier lane's lookup; tests replace it.
var taskSymbolLookup = lookupTaskSymbol

// taskEnsureCodeIndex brings the code index up for the identifier lane; tests that
// replace taskSymbolLookup replace it too, so a stubbed lane never starts an index
// update.
var taskEnsureCodeIndex = ensureCodeIndex

// lookupTaskSymbol answers one identifier through `symbolgraph find-symbol` at the
// identity read carries, scoped to pathGlob, returning its top match with the core's
// match count, ambiguity and degradations. The core reads only `--name=value` flags
// ahead of the positionals (a bare `--max-matches 1` is refused as not a number), so
// coreFlags builds them as SymbolSearchCtx does.
func lookupTaskSymbol(ctx context.Context, root, workspaceID string, read codeIndexRead, name, pathGlob string) (taskSymbolLookupResult, error) {
	args := []string{"find-symbol"}
	args = append(args, read.flags()...)
	args = append(args, coreFlags("max-matches", "1", "path-glob", pathGlob)...)
	args = append(args, root, workspaceID, name)
	out, err := rustcore.RunSymbolgraph(ctx, args...)
	if err != nil {
		return taskSymbolLookupResult{}, err
	}
	var res struct {
		Total        int      `json:"total"`
		Ambiguous    bool     `json:"ambiguous"`
		Degradations []string `json:"degradations"`
		Symbols      []struct {
			NamePath string `json:"name_path"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
			Path     string `json:"path"`
			Line     int    `json:"line"`
			Lines    []int  `json:"lines"`
		} `json:"symbols"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return taskSymbolLookupResult{}, fmt.Errorf("undecodable find-symbol answer: %w", err)
	}
	got := taskSymbolLookupResult{Total: res.Total, Ambiguous: res.Ambiguous, Degradations: res.Degradations}
	if len(res.Symbols) > 0 {
		s := res.Symbols[0]
		got.Top = &taskSymbolAnswer{Path: s.Path, NamePath: s.NamePath, Name: s.Name, Kind: s.Kind, Line: s.Line, Lines: s.Lines}
	}
	return got, nil
}

// taskSymbolRange answers one identifier as a symbol range: its name-path lookup's top
// match, with line bounds and the lane's why, and the lookup itself. The why names a
// top match that is one of several declarations, so the page never presents it as the
// only one.
func taskSymbolRange(ctx context.Context, root, workspaceID string, read codeIndexRead, name, pathGlob string) (*TaskRange, taskSymbolLookupResult, error) {
	res, err := taskSymbolLookup(ctx, root, workspaceID, read, name, pathGlob)
	if err != nil || res.Top == nil {
		return nil, res, err
	}
	s := res.Top
	why := fmt.Sprintf("identifier `%s` declares %s %s at %s:%d", name, s.Kind, s.Name, s.Path, s.Line)
	if res.Ambiguous && res.Total > 1 {
		why += fmt.Sprintf("; the top-ranked of %d declarations named `%s` (search mode=symbol lists them)", res.Total, name)
	}
	return &TaskRange{
		Kind:  "symbol",
		Path:  s.Path,
		Lines: s.Lines,
		Name:  s.NamePath,
		Why:   why,
		Lanes: []string{"identifier"},
	}, res, nil
}

// taskFileRange answers one path hint as a file range when the file exists in the
// workspace (a hint naming a path the tree does not have is dropped, not guessed).
func taskFileRange(root, rel string) *TaskRange {
	clean := strings.TrimPrefix(strings.TrimSpace(rel), "./")
	if clean == "" || strings.HasPrefix(clean, "/") || strings.Contains(clean, "..") {
		return nil
	}
	if !taskFileExists(root, clean) {
		return nil
	}
	return &TaskRange{
		Kind:  "file",
		Path:  clean,
		Why:   fmt.Sprintf("path hint `%s` names this file", clean),
		Lanes: []string{"path"},
	}
}

// taskConceptRanges runs one ranked search of the concept words and returns its top
// hits as file or symbol ranges, each with the concept lane's why. `pathGlob` scopes the
// search, so the concept lane honours the same directory filter the other lanes do.
func taskConceptRanges(ctx context.Context, dataDir, workspaceID string, concepts []string, pathGlob string, limit int) ([]TaskRange, error) {
	raw, err := WorkspaceSearchPage(ctx, dataDir, workspaceID, SearchRequest{
		Query:    strings.Join(concepts, " "),
		PathGlob: pathGlob,
		Limit:    min(limit, TaskMaxRanges),
	})
	if err != nil {
		return nil, err
	}
	var res searchResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("decode concept search: %w", err)
	}
	var out []TaskRange
	for _, h := range res.Hits {
		if len(out) >= limit {
			break
		}
		r := TaskRange{
			Kind:  taskKind(h.Kind),
			Path:  h.Path,
			Name:  h.Name,
			Lanes: []string{"concept"},
		}
		if h.Lines != nil {
			var lines [2]int
			if json.Unmarshal(h.Lines, &lines) == nil {
				r.Lines = lines[:]
			}
		} else if h.Line != nil {
			r.Lines = []int{*h.Line}
		}
		r.Why = fmt.Sprintf("ranked by %s for the concepts %s", fallbackString(h.Reason, "the search"), strings.Join(concepts, ", "))
		out = append(out, r)
	}
	return out, nil
}

// taskKind maps a search hit's kind to the task answer's coarser set.
func taskKind(kind string) string {
	if kind == "symbol" {
		return "symbol"
	}
	return "file"
}

// dedupeTaskRanges drops a range whose kind, path, name and first line repeat an
// earlier one, keeping the first (the identifier and path lanes run before the concept
// lane, so their `why` and memories survive a concept hit on the same range).
func dedupeTaskRanges(ranges []TaskRange) []TaskRange {
	seen := map[string]bool{}
	out := ranges[:0]
	for _, r := range ranges {
		line := 0
		if len(r.Lines) > 0 {
			line = r.Lines[0]
		}
		key := fmt.Sprintf("%s\x00%s\x00%s\x00%d", r.Kind, r.Path, r.Name, line)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, r)
	}
	return out
}

// stalePathsCommits is the bounded commits list a stale memory attaches: the commits
// that touched any of the memory's own anchored paths, newest first, at most three
// across them and read one path at a time through the hardened git policy. It never
// fails the answer: a Git error or a path with no history contributes nothing.
func stalePathsCommits(ctx context.Context, root string, paths []string) []InvalidationCommits {
	const want = 3
	var out []InvalidationCommits
	seen := map[string]bool{}
	for _, p := range paths {
		if len(out) >= want {
			break
		}
		for _, c := range InvalidatingCommits(ctx, root, p, want-len(out)) {
			if seen[c.SHA] {
				continue
			}
			seen[c.SHA] = true
			out = append(out, InvalidationCommits{Commit: c.SHA, Subject: c.Subject, Author: c.Author, Date: c.Date})
			if len(out) >= want {
				break
			}
		}
	}
	return out
}

// taskGlobRegexp translates a Git-style path glob (as path_glob documents: `**` crosses
// `/`, `*` and `?` stay within one name) into a regular expression matched against a
// repo-relative path.
func taskGlobRegexp(glob string) string {
	var b strings.Builder
	b.WriteString("^")
	glob = strings.TrimPrefix(glob, "./")
	for i := 0; i < len(glob); i++ {
		switch c := glob[i]; c {
		case '*':
			if i+1 < len(glob) && glob[i+1] == '*' {
				// `**/` matches zero or more directories; a bare `**` matches anything
				if i+2 < len(glob) && glob[i+2] == '/' {
					b.WriteString("(?:.*/)?")
					i += 2
				} else {
					b.WriteString(".*")
					i++
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return b.String()
}

// taskFileExists reports whether rel names a regular file under root, through the same
// confinement a read uses: an escaping path is not a file. It is a stat, not a read.
func taskFileExists(root, rel string) bool {
	clean, err := ConfineWorkspacePath(root, rel)
	if err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(clean)))
	return err == nil && info.Mode().IsRegular()
}
