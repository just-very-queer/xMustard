// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package workspaceops

// The frame lane of `search mode=task` (C-FRAMES.1). A task that carries a traceback,
// a panic or a stack dump names the code it ran through; evidence.ParseFrames lifts the
// frames out, and this lane resolves each one to an indexed file and the innermost
// symbol whose lines hold the frame's line, then answers those symbols in the lane's
// order: each trace's innermost repository frame first, then the rest of the resolved
// frames in trace and depth order, de-duplicated by symbol. The task answer keeps each
// trace's innermost repository frame at the top of its page and fuses the rest with the
// other lanes' ranges (task_fusion.go), where the frame lane breaks every tie.
//
// Resolution reads only what the index already answers, through the core's file
// overview (index membership, and the outline that places a line in a symbol), plus one
// bounded `git ls-files` listing for the suffix rule. A frame's path resolves by, in
// order:
//
//   - exact: it is an indexed repository-relative path;
//   - root: it is absolute and under the workspace root (or its canonical form), and the
//     rest is an indexed path;
//   - suffix: exactly one tracked path shares the longest separator-anchored suffix with
//     it (the frame's path ends with `/`+path, or the path ends with `/`+the frame's), and
//     that path is indexed. Two candidates at the same length are `ambiguous` and the
//     frame stays unresolved: a guess between namesakes is worse than no answer. A frame
//     the root rule placed under the workspace root names that exact file, so when the
//     index does not hold it (generated, ignored or untracked code) it stays unresolved
//     rather than falling through to a suffix guess about a different file;
//   - class: a Java or Kotlin frame whose package path matched nothing resolves when
//     exactly one tracked file carries its file name. A file name alone does not prove
//     the frame is the repository's (a library class of the same name prints the same
//     file), so such a frame is `lower_bound` and never ranks as a trace's innermost
//     repository frame.
//
// Only a file-shaped path (a name with an extension after a stem) is read: a frame
// naming a directory (`File "src"`, `at f (lib:1:2)`) would cost a whole directory
// overview for nothing, and an extensionless script (`File "bin/manage"`) is left
// unresolved, named in a degradation so `unresolved` is not read as "not indexed". A
// frame whose path path_glob does not admit is never read either: the read budget goes
// to the frames that can answer, and a degradation counts the ones left out.
//
// External frames (installed packages, toolchain sources) were already counted and
// dropped by the parser, which tests an absolute path below the workspace root, and are
// reported as `external_frames`. What a frame answers, and whether it is `lower_bound`,
// follows only what the outline read can show:
//
//   - a line some listed symbol holds answers the narrowest such symbol. The outline is
//     read to a bounded depth and children count (the core caps each parent's children
//     and the answer's symbols), so a deeper symbol may hold the line; the one answered
//     still holds it.
//   - a line no listed symbol holds answers its file line, always `lower_bound`: the
//     outline cannot prove the line is outside every symbol (a capped child list, the
//     extractor's per-file symbol cap, a lexical fallback's bounded spans and top-level
//     truncation all leave symbols out, and only the last is flagged). A flagged
//     truncated outline is also named in the degradations.
//   - a file the index holds without having read it (oversized, past the index's byte
//     envelope, unreadable: its row carries line count 0 and no symbols) answers its
//     file line, `lower_bound`: its lines are unknown, not absent.
//   - a file changed on disk since it was indexed answers as above, `lower_bound`: its
//     line may have moved. A line past such a file's indexed end still answers its file
//     line (the file most often grew before the traceback was taken).
//   - a line past the end of an unchanged indexed file (a stale traceback, or a log
//     line shaped like `path:line`) names no line of it: the frame stays unresolved.
//
// Each of these but the plain cases is named in the degradations. Agentless (MIT)
// informed the coarse-to-fine order and the suffix correction, as ideas only (see
// NOTICE).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"xmustard/api-go/internal/evidence"
	"xmustard/api-go/internal/rustcore"
)

const (
	// TaskMaxFrameReads bounds the file outlines one answer reads to resolve frames.
	TaskMaxFrameReads = 24
	// taskFrameListCap bounds the tracked-path listing the suffix rule reads.
	taskFrameListCap = 256 << 10
	// taskFrameOutlineDepth is the child depth a frame's file outline is read to, so a
	// method inside a class inside a module is placed (the core's own ceiling).
	taskFrameOutlineDepth = 3
)

// Frame statuses.
const (
	frameResolved   = "resolved"
	frameUnresolved = "unresolved"
	frameAmbiguous  = "ambiguous"
)

// TaskFrame is one parsed frame of the task and what it resolved to.
type TaskFrame struct {
	evidence.Frame
	// Status is `resolved`, `unresolved` or `ambiguous` (two or more indexed paths
	// match its suffix equally well, so none is chosen).
	Status string `json:"status"`
	// Resolved is the repository path the frame resolved to, and Via the rule that
	// resolved it (`exact`, `root`, `suffix` or `class`).
	Resolved string `json:"resolved,omitempty"`
	Via      string `json:"via,omitempty"`
	// Symbol is the name path of the narrowest symbol of the file's outline holding the
	// frame's line (the outline is bounded, so a deeper symbol may hold it too).
	Symbol string `json:"symbol,omitempty"`
	// LowerBound is set when the file changed on disk since it was indexed (the symbol
	// is where the index places the line, which may have moved), when no symbol of the
	// outline holds the line (the outline cannot prove none does), when the index
	// holds the file without having read it (its lines are unknown), or when the frame
	// resolved by the class rule (its file matched by name only).
	LowerBound bool `json:"lower_bound,omitempty"`
}

// taskFrameSymbol is one symbol of a file outline.
type taskFrameSymbol struct {
	NamePath string            `json:"name_path"`
	Kind     string            `json:"kind"`
	Lines    [2]int            `json:"lines"`
	Children []taskFrameSymbol `json:"children,omitempty"`
}

// taskFrameFile is an indexed file's outline and whether it changed since indexing.
type taskFrameFile struct {
	Path    string
	Symbols []taskFrameSymbol
	Dirty   bool
	// LineCount is the indexed file's line count: 0 when the index holds the file
	// without having read it (oversized, past the byte envelope or unreadable), which
	// means unknown, not empty. SymbolsTruncated says the outline left some of the
	// file's top-level symbols out.
	LineCount        int
	SymbolsTruncated bool
}

// unread reports whether the index holds the file without having read it: a row kept
// for an oversized, past-envelope or unreadable file stores line count 0 and no
// symbols. A real empty file reads the same; a frame in one is negligible.
func (f *taskFrameFile) unread() bool { return f.LineCount <= 0 }

// taskFrameListMax bounds the frames one degradation names.
const taskFrameListMax = 8

// taskFrameList joins at most taskFrameListMax entries, counting the rest.
func taskFrameList(items []string) string {
	if len(items) <= taskFrameListMax {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:taskFrameListMax], ", "), len(items)-taskFrameListMax)
}

// errTaskFrameIndexUnavailable is a file outline the core could not answer because
// the workspace has no code index.
var errTaskFrameIndexUnavailable = errors.New("the code index is unavailable")

// taskFrameOutline reads one repository path's outline: nil (no error) when the index
// holds no file there. Tests replace it.
var taskFrameOutline = readTaskFrameOutline

// taskFrameIndexFlags brings the code index up to date for root (as every navigation
// read does) and returns the core arguments naming the identity it observed. Tests
// replace it.
var taskFrameIndexFlags = func(ctx context.Context, root string) []string {
	return ensureCodeIndex(ctx, root).flags()
}

// taskFrameListPaths lists the tracked paths whose file name is one of names, and
// whether the listing is complete. Tests replace it.
var taskFrameListPaths = listTaskFramePaths

// readTaskFrameOutline asks the core for the file overview of rel.
func readTaskFrameOutline(ctx context.Context, root, workspaceID string, flags []string, rel string) (*taskFrameFile, error) {
	args := []string{"overview"}
	args = append(append(args, flags...), "--depth="+strconv.Itoa(taskFrameOutlineDepth), root, workspaceID, rel)
	out, err := rustcore.RunSymbolgraph(ctx, args...)
	if err != nil {
		return nil, err
	}
	var res struct {
		Kind             string            `json:"kind"`
		Path             string            `json:"path"`
		LineCount        int               `json:"line_count"`
		Symbols          []taskFrameSymbol `json:"symbols"`
		SymbolsTruncated bool              `json:"symbols_truncated"`
		Freshness        struct {
			Dirty   []string `json:"dirty_paths_touching_result"`
			Omitted int      `json:"dirty_paths_omitted"`
		} `json:"freshness"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, fmt.Errorf("decode the overview of %s: %w", rel, err)
	}
	switch res.Kind {
	case "file":
		return &taskFrameFile{
			Path:             res.Path,
			Symbols:          res.Symbols,
			Dirty:            slices.Contains(res.Freshness.Dirty, res.Path) || res.Freshness.Omitted > 0,
			LineCount:        res.LineCount,
			SymbolsTruncated: res.SymbolsTruncated,
		}, nil
	case "unavailable":
		return nil, errTaskFrameIndexUnavailable
	default:
		// a directory or a path the index does not hold is not a frame's file
		return nil, nil
	}
}

// listTaskFramePaths runs one `git ls-files` for every tracked path named one of
// names, under the hardened Git policy and the helper-child limit. A name carrying a
// pathspec wildcard or magic is never asked for.
func listTaskFramePaths(ctx context.Context, root string, names []string) ([]string, bool, error) {
	args := []string{"ls-files", "-z", "--cached", "--"}
	for _, n := range names {
		args = append(args, n, "*/"+n)
	}
	out, clipped, _, err := runGitStream(ctx, root, args, taskFrameListCap)
	if err != nil {
		return nil, false, err
	}
	var paths []string
	for p := range bytes.SplitSeq(out, []byte{0}) {
		if len(p) > 0 {
			paths = append(paths, string(p))
		}
	}
	if clipped && len(paths) > 0 {
		// the last entry may be cut mid-path
		paths = paths[:len(paths)-1]
	}
	return paths, !clipped, nil
}

// taskFrameNameListable reports whether a file name can be listed by a plain pathspec
// and names a source file: no wildcard, escape or leading magic, not a directory
// (`.`, `..`, `/`, whose pathspec lists the whole tree or leaves the repository and
// would spoil the listing every other frame of the answer shares), and an extension
// after a stem.
func taskFrameNameListable(name string) bool {
	if name == "" || strings.ContainsAny(name, "*?[]\\/") || strings.HasPrefix(name, ":") {
		return false
	}
	return taskFrameFileShaped(name)
}

// taskFrameFileShaped reports whether a file name has an extension after a stem: only
// such a frame path is read, since a directory's overview is a whole subtree's.
func taskFrameFileShaped(name string) bool {
	ext := path.Ext(name)
	return len(ext) > 1 && len(ext) < len(name)
}

// frameResolver resolves one answer's frames, reading each file at most once.
type frameResolver struct {
	root, workspaceID string
	flags             []string
	roots             []string
	files             map[string]*taskFrameFile
	reads             int
	readCut           bool
	unavailable       bool
	failed            error
}

// file reads rel's outline once; nil when the index holds no file there, the read
// budget is spent or the index is unavailable.
func (r *frameResolver) file(ctx context.Context, rel string) *taskFrameFile {
	if f, ok := r.files[rel]; ok {
		return f
	}
	if r.unavailable {
		return nil
	}
	if r.reads >= TaskMaxFrameReads {
		r.readCut = true
		return nil
	}
	r.reads++
	f, err := taskFrameOutline(ctx, r.root, r.workspaceID, r.flags, rel)
	switch {
	case errors.Is(err, errTaskFrameIndexUnavailable):
		r.unavailable = true
	case err != nil && r.failed == nil:
		r.failed = err
	}
	r.files[rel] = f
	return f
}

// relCandidate is the repository-relative form of a frame path, by the exact or the
// root rule, or "" when it has none.
func (r *frameResolver) relCandidate(p string) (rel, via string) {
	if taskFrameAbsolute(p) {
		for _, root := range r.roots {
			if rest, ok := strings.CutPrefix(p, root+"/"); ok {
				if clean := taskFrameClean(rest); clean != "" {
					return clean, "root"
				}
			}
		}
		return "", ""
	}
	if clean := taskFrameClean(p); clean != "" {
		return clean, "exact"
	}
	return "", ""
}

// taskFrameAbsolute reports whether a normalized frame path is absolute (POSIX or a
// Windows drive).
func taskFrameAbsolute(p string) bool {
	return strings.HasPrefix(p, "/") || (len(p) > 2 && p[1] == ':' && p[2] == '/')
}

// taskFrameClean is a relative frame path cleaned, or "" when it leaves the root.
func taskFrameClean(p string) string {
	c := path.Clean(p)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") || strings.HasPrefix(c, "/") {
		return ""
	}
	return c
}

// taskFrameSuffixMatch picks the tracked path sharing the longest separator-anchored
// suffix with the frame path p: unique at the longest is a match, two or more there is
// ambiguous, none is no match.
func taskFrameSuffixMatch(p string, tracked []string) (match string, ambiguous bool) {
	best, count := 0, 0
	for _, t := range tracked {
		shared := 0
		switch {
		case t == p:
			shared = strings.Count(t, "/") + 1
		case strings.HasSuffix(p, "/"+t):
			// the frame's path is longer: a checkout elsewhere (CI, a container)
			shared = strings.Count(t, "/") + 1
		case strings.HasSuffix(t, "/"+p):
			// the frame's path is shorter: printed relative to a package or crate
			shared = strings.Count(p, "/") + 1
		default:
			continue
		}
		switch {
		case shared > best:
			best, count, match = shared, 1, t
		case shared == best:
			count++
		}
	}
	if count > 1 {
		return "", true
	}
	return match, false
}

// symbolAtLine is the narrowest symbol of an outline, at any depth, whose lines hold
// line. A child is searched even when its parent's lines do not hold it: a Go method is
// listed under its receiver type, whose own lines are the type declaration's.
func symbolAtLine(symbols []taskFrameSymbol, line int) *taskFrameSymbol {
	var best *taskFrameSymbol
	var walk func([]taskFrameSymbol)
	walk = func(level []taskFrameSymbol) {
		for i := range level {
			s := &level[i]
			if s.Lines[0] <= line && line <= s.Lines[1] &&
				(best == nil || s.Lines[1]-s.Lines[0] <= best.Lines[1]-best.Lines[0]) {
				// at an equal span the deeper symbol wins: it is walked later
				best = s
			}
			walk(s.Children)
		}
	}
	walk(symbols)
	return best
}

// taskFrameLane parses the task's frames, resolves them and answers the frame lane's
// ranges (at most limit, each admitted by path_glob), the decomposition's frames, and
// any degradation the lane met.
func taskFrameLane(ctx context.Context, root, workspaceID, task string, limit int, admit func(string) bool) ([]TaskRange, []TaskFrame, int, []string) {
	var roots []string
	for _, c := range []string{root, canonicalRoot(root)} {
		c = strings.TrimSuffix(filepath.ToSlash(c), "/")
		if c != "" && !slices.Contains(roots, c) {
			roots = append(roots, c)
		}
	}
	// the external-path patterns are tried below the root, so a workspace that itself
	// sits under a vendor/ or node_modules/ directory keeps its own frames
	parsed := evidence.ParseFramesUnder(task, roots)
	if len(parsed.Frames) == 0 {
		var degr []string
		if parsed.Truncated {
			degr = append(degr, fmt.Sprintf("the frame parse read the first %d bytes of the task", evidence.MaxFrameScanBytes))
		}
		return nil, nil, parsed.External, append(degr, taskFrameParseLosses(parsed)...)
	}
	r := &frameResolver{
		root: root, workspaceID: workspaceID,
		flags: taskFrameIndexFlags(ctx, root),
		files: map[string]*taskFrameFile{},
		roots: roots,
	}
	frames := make([]TaskFrame, len(parsed.Frames))
	for i, f := range parsed.Frames {
		frames[i] = TaskFrame{Frame: f, Status: frameUnresolved}
	}
	// Innermost frames first, so the read budget goes where the lane's first ranges come
	// from: every trace's depth 0, then every trace's depth 1, and so on.
	order := make([]int, len(frames))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if d := frames[a].Depth - frames[b].Depth; d != 0 {
			return d
		}
		return frames[a].Trace - frames[b].Trace
	})
	// Pass 1: the exact and root rules. A frame the root rule placed under the root
	// names that file: when the index does not hold it, no suffix rule guesses another.
	// A path path_glob does not admit is never read. An out-of-scope relative path still
	// goes on to the suffix rule: it may be printed relative to a package or crate whose
	// full path is in scope.
	var pending []int
	outOfScope := map[int]bool{}
	for _, i := range order {
		rel, via := r.relCandidate(frames[i].Path)
		if rel != "" && !admit(rel) {
			outOfScope[i] = true
		}
		// a path with no extension (a directory, most often) is never read: its overview
		// is a whole subtree's
		if rel != "" && !outOfScope[i] && taskFrameFileShaped(path.Base(rel)) && r.file(ctx, rel) != nil {
			frames[i].Status, frames[i].Resolved, frames[i].Via = frameResolved, rel, via
			continue
		}
		if via == "root" {
			continue
		}
		pending = append(pending, i)
	}
	// Pass 2: one listing of the tracked paths named like a pending frame's file, then
	// the suffix rule (and the class rule for a Java frame).
	var degr []string
	if len(pending) > 0 && !r.unavailable {
		var names []string
		for _, i := range pending {
			if n := path.Base(frames[i].Path); taskFrameNameListable(n) && !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
		var tracked []string
		complete, cut := true, false
		if len(names) > 0 {
			var lerr error
			tracked, complete, lerr = taskFrameListPaths(ctx, root, names)
			if lerr != nil {
				// a failed listing is not a cut one: nothing was listed to match against
				degr = append(degr, "frame lane: the suffix rule could not list tracked paths: "+lerr.Error())
			}
			cut = lerr == nil && !complete
		}
		for _, i := range pending {
			name := path.Base(frames[i].Path)
			var same []string
			for _, t := range tracked {
				if path.Base(t) == name {
					same = append(same, t)
				}
			}
			match, ambiguous := taskFrameSuffixMatch(frames[i].Path, same)
			via := "suffix"
			if match == "" && !ambiguous && frames[i].Format == evidence.FrameJava && len(same) > 0 {
				// the package path matched nothing: the file name alone, unique only
				if len(same) == 1 {
					match, via = same[0], "class"
				} else {
					ambiguous = true
				}
			}
			switch {
			case ambiguous || (match != "" && !complete):
				// a cut listing cannot prove the match is the only one
				frames[i].Status = frameAmbiguous
			case match != "" && !admit(match):
				outOfScope[i] = true
			case match != "" && r.file(ctx, match) != nil:
				frames[i].Status, frames[i].Resolved, frames[i].Via = frameResolved, match, via
			}
		}
		if cut {
			degr = append(degr, fmt.Sprintf("frame lane: the tracked-path listing was cut at %d bytes, so a suffix match could not be proven unique", taskFrameListCap))
		}
	}
	// Place each resolved frame in its symbol (see the package comment for what each
	// case answers).
	var pastEnd, grown, unread, unplaced, extensionless []string
	for i := range frames {
		at := fmt.Sprintf("`%s:%d`", frames[i].Path, frames[i].Line)
		if frames[i].Status != frameResolved {
			if frames[i].Status == frameUnresolved && !taskFrameFileShaped(path.Base(frames[i].Path)) {
				extensionless = append(extensionless, at)
			}
			continue
		}
		f := r.files[frames[i].Resolved]
		switch {
		case f.unread():
			// the index holds the row but never read the file: line count 0, no symbols
			unread = append(unread, fmt.Sprintf("%s (%s)", at, frames[i].Resolved))
		case frames[i].Line > f.LineCount && f.Dirty:
			// the file most often grew before the traceback was taken: keep its innermost
			// frame, on its file line
			grown = append(grown, fmt.Sprintf("%s (%s had %d lines when indexed)", at, frames[i].Resolved, f.LineCount))
		case frames[i].Line > f.LineCount:
			pastEnd = append(pastEnd, fmt.Sprintf("%s (%s has %d lines)", at, frames[i].Resolved, f.LineCount))
			frames[i].Status, frames[i].Resolved, frames[i].Via = frameUnresolved, "", ""
			continue
		}
		if s := symbolAtLine(f.Symbols, frames[i].Line); s != nil {
			frames[i].Symbol = s.NamePath
		} else if f.SymbolsTruncated {
			unplaced = append(unplaced, at)
		}
		// no listed symbol holding the line is not proof that none does, and a file
		// matched by its name alone (the class rule) is not proven to be the frame's
		frames[i].LowerBound = f.Dirty || frames[i].Symbol == "" || frames[i].Via == "class"
	}
	if len(pastEnd) > 0 {
		degr = append(degr, "frame lane: a frame's line is past its indexed file's end, so it is unresolved: "+taskFrameList(pastEnd))
	}
	if len(grown) > 0 {
		degr = append(degr, "frame lane: a frame's line is past its file's indexed end and the file changed since it was indexed, so it answers its file line (lower_bound): "+taskFrameList(grown))
	}
	if len(unread) > 0 {
		degr = append(degr, "frame lane: the index holds a frame's file without having read it (oversized, past the index's byte envelope or unreadable), so its lines and symbols are unknown and the frame answers its file line (lower_bound): "+taskFrameList(unread))
	}
	if len(unplaced) > 0 {
		degr = append(degr, "frame lane: a frame is outside every symbol of a truncated file outline, so the symbol holding it is unknown (lower_bound): "+taskFrameList(unplaced))
	}
	if len(extensionless) > 0 {
		degr = append(degr, "frame lane: a frame path without a file extension is not read (it may name a directory), so it is unresolved: "+taskFrameList(extensionless))
	}
	skipped := 0
	for i := range outOfScope {
		if frames[i].Status == frameUnresolved {
			skipped++
		}
	}
	if skipped > 0 {
		degr = append(degr, fmt.Sprintf("frame lane: %d frame(s) name a path outside path_glob and were not resolved", skipped))
	}
	if r.unavailable {
		degr = append(degr, "frame lane: "+errTaskFrameIndexUnavailable.Error()+"; its frames are unresolved")
	}
	if r.failed != nil {
		degr = append(degr, "frame lane: a file outline read failed: "+r.failed.Error())
	}
	if r.readCut {
		degr = append(degr, fmt.Sprintf("frame lane: resolution stopped at %d file reads; later frames are unresolved", TaskMaxFrameReads))
	}
	if parsed.Truncated {
		degr = append(degr, fmt.Sprintf("the frame parse stopped at its cap (%d frames, %d bytes)", evidence.MaxFrames, evidence.MaxFrameScanBytes))
	}
	degr = append(degr, taskFrameParseLosses(parsed)...)
	return taskFrameRanges(frames, r.files, limit, admit), frames, parsed.External, degr
}

// taskFrameParseLosses names what the parser read and did not keep: frames it matched
// but discarded (a line number of 0, an over-long path) and over-long lines holding a
// location shape that it did not read. Neither is in decomposition.frames or
// external_frames, so without this a caller could not tell a location was lost.
func taskFrameParseLosses(parsed evidence.Frames) []string {
	var degr []string
	if parsed.Discarded > 0 {
		degr = append(degr, fmt.Sprintf("frame lane: %d frame(s) were discarded by the parser (a line number of 0 or a path over its length bound)", parsed.Discarded))
	}
	if parsed.LongLines > 0 {
		degr = append(degr, fmt.Sprintf("frame lane: %d line(s) over the parser's line-length bound hold a location shape and were not read", parsed.LongLines))
	}
	return degr
}

// taskFrameRanges orders the resolved frames into the lane's ranges: each trace's
// innermost resolved frame first, in trace order, then the rest by trace and depth;
// a symbol (or, outside any symbol, a file line) answers once. A frame resolved by the
// class rule (its file matched by name only, so it may be a library's class of the same
// name) is never taken as a trace's innermost repository frame: it ranks with the rest.
func taskFrameRanges(frames []TaskFrame, files map[string]*taskFrameFile, limit int, admit func(string) bool) []TaskRange {
	var first, rest []int
	innermost := map[int]bool{}
	byPosition := make([]int, 0, len(frames))
	for i := range frames {
		if frames[i].Status == frameResolved && admit(frames[i].Resolved) {
			byPosition = append(byPosition, i)
		}
	}
	slices.SortStableFunc(byPosition, func(a, b int) int {
		if d := frames[a].Trace - frames[b].Trace; d != 0 {
			return d
		}
		return frames[a].Depth - frames[b].Depth
	})
	for _, i := range byPosition {
		if !innermost[frames[i].Trace] && frames[i].Via != "class" {
			innermost[frames[i].Trace] = true
			first = append(first, i)
		} else {
			rest = append(rest, i)
		}
	}
	seen := map[string]bool{}
	var out []TaskRange
	for n, i := range append(first, rest...) {
		if len(out) >= limit {
			break
		}
		f := frames[i]
		file := files[f.Resolved]
		r := TaskRange{Kind: "file", Path: f.Resolved, Lanes: []string{"frame"}}
		var where string
		if s := symbolAtLine(file.Symbols, f.Line); s != nil {
			r.Kind, r.Name, r.Lines = "symbol", s.NamePath, []int{s.Lines[0], s.Lines[1]}
			where = fmt.Sprintf("is in %s %s, lines %d-%d", s.Kind, s.NamePath, s.Lines[0], s.Lines[1])
		} else {
			r.Lines = []int{f.Line, f.Line}
			switch {
			case file.unread():
				where = "is in a file the index holds without having read it (oversized, past the index's byte envelope or unreadable), so its lines and symbols are unknown"
			case file.SymbolsTruncated:
				where = "is outside every symbol of the file's truncated outline, so the symbol holding it is unknown"
			default:
				where = "is not inside any symbol the file's outline lists, so the symbol holding it, if any, is unknown"
			}
			if !file.unread() && f.Line > file.LineCount {
				where += fmt.Sprintf("; the line is past the file's indexed end (%d lines)", file.LineCount)
			}
		}
		key := r.Kind + "\x00" + r.Path + "\x00" + r.Name
		if r.Kind == "file" {
			key += "\x00" + strconv.Itoa(f.Line)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		position := fmt.Sprintf("trace %d, depth %d", f.Trace, f.Depth)
		if n < len(first) {
			position = fmt.Sprintf("innermost repository frame of trace %d", f.Trace)
		}
		why := fmt.Sprintf("lane=frame: `%s:%d` (%s) %s", f.Path, f.Line, position, where)
		switch f.Via {
		case "exact":
		case "class":
			why += fmt.Sprintf("; resolved to %s by the class rule (only its file name matched, so it may be another package's class of that name)", f.Resolved)
		default:
			why += fmt.Sprintf("; resolved to %s by the %s rule", f.Resolved, f.Via)
		}
		switch {
		case f.LowerBound && file.Dirty:
			why += "; the file changed since it was indexed, so the line may have moved (lower_bound)"
		case f.LowerBound:
			why += " (lower_bound)"
		}
		r.Why = why
		// a trace's innermost repository frame keeps the top of the fused page
		r.pinned = n < len(first)
		out = append(out, r)
	}
	return out
}
