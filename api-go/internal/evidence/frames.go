// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package evidence

// Stack-frame parsing (C-FRAMES.1). A traceback, panic or stack dump names the code it
// ran through as `path:line` frames; ParseFrames lifts them out of text so a caller can
// resolve each one to an indexed symbol (search mode=task's `frame` lane, and later the
// why_failed suspects, which take the parsed frames as JSON). It is the structured
// counterpart of the reducer's stackLine (reduce.go), which only marks such lines to
// keep them: the same shapes, plus the ones stackLine does not need to tell apart
// (Rust's `panicked at`, Java's `Class.method(File.java:N)`, a bare `p.ext:N:C`).
//
// Decision (a deviation from the C-FRAMES.1 plan, which said to extend stackLine and
// reuse workspaceops' mentionedPaths): neither fits, so this is a separate parser.
// stackLine answers one bool per line, and widening it to return a frame would change
// what the reducer keeps for every caller of reduce. mentionedPaths returns bare
// path-like tokens (`[\w./-]+\.[A-Za-z]{1,5}`, in workspaceops, which evidence cannot
// import): no line number, no trace or depth, no function, a token per path rather
// than per frame, and no character outside its class, so it cuts a Windows drive or a
// path with a space or `@` and matches host names (`example.com`) no frame names.
// A frame needs all of those, and the external-location tests run on the whole path.
//
// Parsing is deterministic and bounded: the first MaxFrameScanBytes of the text are
// read, at most MaxFrames frames are kept, and every pattern is anchored per line. The
// patterns are tried in a fixed order and the first that matches a line wins:
//
//  1. Python   `File "p", line N, in f`
//  2. Go       `\tp.go:N +0x..` under its function line, and `goroutine N [..]:` headers
//  3. Rust     `panicked at p.rs:N:C` and a backtrace's `at p.rs:N:C`
//  4. JS/TS    `at f (p:N:C)`, `at async f (p:N:C)` and `at p:N:C`, the column optional
//     when the file carries a source extension
//  5. Java     `at a.b.C$D.m(F.java:N)` (Kotlin, Scala and Groovy files too)
//  6. generic  `p.ext:N` or `p.ext:N:C` for a known source extension
//
// A frame from a location outside the repository — an installed or vendored package
// (site-packages, node_modules, a `vendor/` directory, the Go module cache, Cargo's
// registry), a toolchain's own sources (the Python standard library, GOROOT, `/rustc/`,
// Node's `node:` and, in a JS frame only, Node's own `internal/*.js` subtrees) or a JDK
// or JUnit class — is counted in External and dropped: it can never resolve to an
// indexed symbol, and a vendored copy of the same package in the repository must not be
// matched by a suffix of it. A Go frame is the standard library's when its function's
// import path starts with a standard-library root (no dot in that first element, so
// `go.etcd.io/...` is a module, not package `go`) and its file is not below a workspace
// root the caller names: a GOPATH-mode workspace's own `internal/store.(*S).Load` at
// `<root>/src/internal/store/store.go` is its own frame. Without a root, or for a
// relative (`-trimpath`) path, such a function still reads as the standard library's,
// since its printed path cannot tell the two apart.
//
// The path patterns are tried on the part of a frame's path below the workspace root
// when the caller names the root (ParseFramesUnder): a workspace that itself sits under
// a `vendor/`, `node_modules/`, `site-packages/` or `lib/pythonX/` directory (a
// dependency opened as the workspace to patch it) keeps its own absolute frames, while a
// virtualenv or `node_modules/` inside the workspace stays external. A relative frame
// path, which names no root, is tried whole. A `vendor/` frame is external even when a
// `.xmustardignore` `!vendor/` puts vendored files back into the index: telling the two
// apart would cost an index read per vendored frame, and a panic through vendored code
// prints many.
//
// Frames are grouped into traces (one Python traceback, one goroutine, one panic, one
// exception's `at` run, one generic location), and Depth counts from each trace's
// innermost frame: Python prints the innermost frame last, every other format first. A
// JS or Java `at` frame continues the trace of the frame line above it whether or not
// the line is indented (a trace pasted through chat or Markdown often loses its
// indentation); an unindented `at` line that reads as no frame continues it only when it
// directly follows one, so prose like "at least see x.py:3" elsewhere stays a location.

import (
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	// MaxFrames is the most frames one parse keeps.
	MaxFrames = 64
	// MaxFrameScanBytes is how much of the text one parse reads.
	MaxFrameScanBytes = 16 << 10
	// maxFramePathLen bounds one frame's path; a longer token is not a path.
	maxFramePathLen = 512
	// maxFrameLineLen bounds a line the patterns are tried on.
	maxFrameLineLen = 2048
)

// Frame formats.
const (
	FramePython  = "python"
	FrameGo      = "go"
	FrameRust    = "rust"
	FrameJS      = "js"
	FrameJava    = "java"
	FrameGeneric = "generic"
)

// Frame is one parsed stack frame.
type Frame struct {
	// Path is the frame's file as printed, with `\` turned into `/`, a `file://` or
	// `webpack://` scheme and a leading `./` removed. For a Java frame it is the path
	// the class implies: the package as directories plus the printed file name.
	Path string `json:"path"`
	// Line is the 1-based line; Column is set when the frame prints one.
	Line   int `json:"line"`
	Column int `json:"column,omitempty"`
	// Func is the function, method or symbol the frame prints, when it prints one.
	Func string `json:"func,omitempty"`
	// Class is a Java frame's declaring class (`a.b.C$D`).
	Class string `json:"class,omitempty"`
	// Format is the pattern that matched: python, go, rust, js, java or generic.
	Format string `json:"format"`
	// Trace numbers the trace the frame belongs to, from 0 in text order; only traces
	// that kept a frame are numbered.
	Trace int `json:"trace"`
	// Depth is the frame's distance from its trace's innermost kept frame (0).
	Depth int `json:"depth"`
}

// Frames is one parse's result.
type Frames struct {
	Frames []Frame `json:"frames"`
	// External counts the frames dropped as outside the repository.
	External int `json:"external_frames"`
	// Discarded counts the frames a pattern matched but that were not kept: a line
	// number of 0 or a path longer than 512 bytes. LongLines counts the lines longer
	// than 2048 bytes that were not read although they hold a location shape. Neither
	// is in Frames or External, so a caller names them rather than lose them silently.
	Discarded int `json:"discarded_frames,omitempty"`
	LongLines int `json:"long_lines,omitempty"`
	// Truncated is set when the text was longer than MaxFrameScanBytes or held more
	// than MaxFrames frames.
	Truncated bool `json:"truncated,omitempty"`
}

const (
	framePythonPattern = `^\s*File "([^"]+)", line (\d+)(?:, in (\S.*?))?\s*$`
	frameGoFilePattern = `^\s+(\S.*?\.go):(\d+)(?: \+0x[0-9a-fA-F]+)?\s*$`
	// a Rust panic: `panicked at src/x.rs:3:5:` (1.73+) or `panicked at 'msg', src/x.rs:3:5`
	frameRustPanicPattern = `panicked at (?:.*?, )?([^\s',]+\.rs):(\d+):(\d+)`
	frameRustAtPattern    = `^\s+at (\S+\.rs):(\d+)(?::(\d+))?\s*$`
	frameRustFuncPattern  = `^\s*\d+:\s+(?:0x[0-9a-fA-F]+ - )?(\S.*?)\s*$`
	frameJSPattern        = `^\s*at (?:async )?(?:(\S.*?) \()?((?:file://|webpack://)?[^\s()]+?):(\d+)(?::(\d+))?\)?\s*$`
	frameJavaPattern      = `^\s*at (?:[\w.$-]*/+)?([\w$]+(?:\.[\w$]+)*)\.([\w$<>-]+)\(([\w$.-]+\.(?:java|kt|kts|scala|groovy)):(\d+)\)\s*$`
	frameGenericPattern   = `(?:^|[\s"'(\[<=,])((?:[A-Za-z]:)?[\w.@+/\\-]*[\w-]\.(?:` + genericFrameExts + `)):(\d+)(?::(\d+))?(?:[^\w.]|$)`
	frameAtLinePattern    = `^\s+at\s`
	frameBareAtPattern    = `^at\s`
	frameGoHeaderPattern  = `^goroutine \d+ \[`
	framePyHeaderPattern  = `^\s*Traceback \(most recent call last\):`
)

// genericFrameExts are the source extensions a bare `p.ext:N` must carry to be a
// frame: a table, not a heuristic, so `host:8080` or `v1.2:3` never is one.
const genericFrameExts = `go|rs|py|pyi|ts|tsx|mts|cts|js|jsx|mjs|cjs|java|kt|kts|scala|groovy|swift|c|h|cc|cpp|cxx|hpp|hh|cs|rb|php|ex|exs|erl|lua|dart|zig|vue|svelte`

// externalPath matches a path outside the repository's own code: an installed or
// vendored package, or a toolchain's own sources.
//
//   - The Go module cache is matched by its versioned shape (`pkg/mod/<module>@v<version>/`
//     or `pkg/mod/cache/`), so a repository's own `pkg/mod` package is not taken for it.
//   - A `vendor/` directory holds third-party copies, and the code index skips every
//     one, so its frame can never resolve: it is external, and must not reach the suffix
//     rule, where `/x/vendor/foo/a.go` would match the repository's own `foo/a.go`.
//   - GOROOT is matched by its `src/<std package>/` shape under a `go`, `golang`
//     (Fedora and RHEL's `/usr/lib/golang`), `libexec`, `go1.N` or goenv's
//     `.goenv/versions` directory, with any version or architecture elements between (a
//     CI toolcache's `go/1.22.0/x64/src/runtime/`), so a standard-library frame without
//     a function line is still recognized by its path, and so is one under a workspace
//     root that is the toolchain's ancestor (a root at `$HOME`), where the function rule
//     defers to the root (see goStdFunc).
//   - A bare `internal/` path is not here: it is a common repository layout (Go's
//     `internal/` packages, a Rust workspace's crates); only a JS frame naming one of
//     Node's own internal sources is Node's (nodeInternal).
const externalPathPattern = `(?:^|/)(?:site-packages|dist-packages|node_modules|vendor|\.cargo/registry|\.cargo/git|\.rustup/toolchains)/` +
	`|(?:^|/)pkg/mod/(?:cache/|[^@]*@v\d)` +
	`|^/rustc/|^node:|^<|/lib(?:64)?/python\d[\d.]*/|^[A-Za-z]:/Python\d+/Lib/` +
	`|(?:^|/)(?:go|golang|libexec|go-?\d[\w.]*|\.goenv/versions)(?:/(?:\d[\w.]*|x64|x86|amd64|arm64|386))*/src/(?:` + goStdRoots + `)/`

// goStdRoots are the Go standard library's top-level packages, for GOROOT frames and
// standard-library function names.
const goStdRoots = `archive|bufio|builtin|bytes|cmp|compress|container|context|crypto|database|debug|embed|encoding|errors|expvar|flag|fmt|go|hash|html|image|index|internal|io|iter|log|maps|math|mime|net|os|path|plugin|reflect|regexp|runtime|slices|sort|strconv|strings|structs|sync|syscall|testing|text|time|unicode|unique|unsafe|weak|vendor`

// nodeInternal matches how Node before 16 printed its own sources in a JS frame
// (`at Module._compile (internal/modules/cjs/loader.js:1085:14)`); Node 16 and later
// print `node:internal/...`, which externalPath matches. Only a `.js` file under one of
// Node's own internal subtrees, or one of its top-level internal modules, matches, and
// only for a frame printed without a URL scheme: a Jest frame relative to rootDir
// (`internal/auth.test.ts`), a webpack source (`webpack:///./internal/x.ts`) and a
// repository's own `internal/<name>.js` keep their frames.
const nodeInternalPattern = `^internal/(?:` +
	`(?:bootstrap|child_process|cluster|console|crypto|dns|fs|http2|main|modules|per_context|perf|policy|process|readline|repl|source_map|streams|test_runner|util|vm|webstreams|worker)/[\w./-]+` +
	`|async_hooks|buffer|child_process|errors|event_target|fixed_queue|http|net|priority_queue|stream_base_commons|timers|tls|url|util|validators|vm|worker` +
	`)\.js$`

// goStdFunc matches a standard-library Go function: its import path's first element is
// a standard-library root, followed by a `/` (`net/http.X`), the argument list, the end,
// or a `.` that no `/` follows (`fmt.Println`, `sync.(*Once).Do`). A module path's first
// element carries a dot (`go.etcd.io/etcd/...`, `log.example.com/x.F`), and a `/`
// follows that dot, so a module named like a root is never the standard library's.
const goStdFuncPattern = `^(?:` + goStdRoots + `|panic)(?:/|\(|$|\.[^/]*$)`

// javaExternalClass matches a JDK, language-runtime or JUnit class. Build-tool
// namespaces (`org.apache.maven.`, `org.gradle.`) are not here: `org.apache.maven.plugins`
// is a Maven plugin project's own package by convention, so a frame there may be the
// repository's; such a frame goes to the resolver, whose path and unique-only class
// rules decide.
const javaExternalClassPattern = `^(?:java|javax|jdk|sun|com\.sun|kotlin|kotlinx|scala|org\.junit|junit)\.`

// frameSourceExt matches a file name carrying a known source extension: a JS `at` frame
// printed without a column must name one, so `at 10:30` or `at example.com:8080` in a
// log line is not taken for a frame.
const frameSourceExtPattern = `[^/]\.(?:` + genericFrameExts + `)$`

// frameRegexps are the parser's compiled patterns. They are compiled on the first
// parse, not at package init: the evidence package is linked into every xMustard
// binary, and a process that never parses a frame should not carry them.
type frameRegexps struct {
	framePython, frameGoFile, frameRustPanic, frameRustAt, frameRustFunc, frameJS, frameJava,
	frameGeneric, frameAtLine, frameBareAt, frameGoHeader, framePyHeader, externalPath, nodeInternal, goStdFunc,
	javaExternalClass, frameSourceExt *regexp.Regexp
}

var frameRE = sync.OnceValue(func() *frameRegexps {
	return &frameRegexps{
		framePython:       regexp.MustCompile(framePythonPattern),
		frameGoFile:       regexp.MustCompile(frameGoFilePattern),
		frameRustPanic:    regexp.MustCompile(frameRustPanicPattern),
		frameRustAt:       regexp.MustCompile(frameRustAtPattern),
		frameRustFunc:     regexp.MustCompile(frameRustFuncPattern),
		frameJS:           regexp.MustCompile(frameJSPattern),
		frameJava:         regexp.MustCompile(frameJavaPattern),
		frameGeneric:      regexp.MustCompile(frameGenericPattern),
		frameAtLine:       regexp.MustCompile(frameAtLinePattern),
		frameBareAt:       regexp.MustCompile(frameBareAtPattern),
		frameGoHeader:     regexp.MustCompile(frameGoHeaderPattern),
		framePyHeader:     regexp.MustCompile(framePyHeaderPattern),
		externalPath:      regexp.MustCompile(externalPathPattern),
		nodeInternal:      regexp.MustCompile(nodeInternalPattern),
		goStdFunc:         regexp.MustCompile(goStdFuncPattern),
		javaExternalClass: regexp.MustCompile(javaExternalClassPattern),
		frameSourceExt:    regexp.MustCompile(frameSourceExtPattern),
	}
})

// ParseFrames lifts the stack frames out of text (see the package comment above).
func ParseFrames(text string) Frames {
	return ParseFramesUnder(text, nil)
}

// ParseFramesUnder is ParseFrames for a workspace at roots (slash paths, no trailing
// slash): an absolute frame path under one of them is tested against the external-path
// patterns by its part below the root, so the root's own location never makes a frame
// external.
func ParseFramesUnder(text string, roots []string) Frames {
	p := frameParser{trace: -1, roots: roots}
	if len(text) > MaxFrameScanBytes {
		text = text[:MaxFrameScanBytes]
		// never parse a half line at the cut
		if i := strings.LastIndexByte(text, '\n'); i >= 0 {
			text = text[:i]
		}
		p.out.Truncated = true
	}
	for line := range strings.Lines(text) {
		p.line(strings.TrimRight(line, "\r\n"))
	}
	p.finish()
	// number the traces that kept a frame densely, in text order
	next, seen := 0, map[int]int{}
	for i := range p.out.Frames {
		t := p.out.Frames[i].Trace
		n, ok := seen[t]
		if !ok {
			n, next = next, next+1
			seen[t] = n
		}
		p.out.Frames[i].Trace = n
	}
	if p.out.Frames == nil {
		p.out.Frames = []Frame{}
	}
	return p.out
}

type frameParser struct {
	out Frames
	// trace is the current trace and traceFormat its frames' format.
	trace       int
	traceFormat string
	// traceStart is the index in out.Frames of the current trace's first kept frame.
	traceStart int
	// prev is the previous line; prevAt says whether it was an `at` line.
	prev   string
	prevAt bool
	// rustFunc is the function a Rust backtrace's numbered line named, for its `at` line.
	rustFunc string
	// roots are the workspace roots the external-path patterns are tried below.
	roots []string
}

func (p *frameParser) line(line string) {
	// cont is set when the line continues an `at` run without being indented
	cont := false
	defer func() {
		p.prev = line
		p.prevAt = cont || frameRE().frameAtLine.MatchString(line)
	}()
	if len(line) > maxFrameLineLen {
		// not read (a minified bundle or a dumped payload); counted when it holds a
		// location shape, so a frame in it is not lost without a word
		if frameRE().framePython.MatchString(line) || frameRE().frameGeneric.MatchString(line) || frameRE().frameJS.MatchString(line) {
			p.out.LongLines++
		}
		return
	}
	switch {
	case frameRE().framePyHeader.MatchString(line):
		p.newTrace(FramePython)
		return
	case frameRE().frameGoHeader.MatchString(line):
		p.newTrace(FrameGo)
		return
	}
	if m := frameRE().framePython.FindStringSubmatch(line); m != nil {
		p.ensureTrace(FramePython)
		p.add(Frame{Path: m[1], Line: frameInt(m[2]), Func: m[3], Format: FramePython})
		return
	}
	if m := frameRE().frameGoFile.FindStringSubmatch(line); m != nil && !frameRE().frameAtLine.MatchString(line) {
		fn := goFuncOf(p.prev)
		p.ensureTrace(FrameGo)
		f := Frame{Path: m[1], Line: frameInt(m[2]), Func: fn, Format: FrameGo}
		if fn != "" && frameRE().goStdFunc.MatchString(fn) && !p.underRoot(normalizeFramePath(m[1])) {
			p.out.External++
			return
		}
		p.add(f)
		return
	}
	if m := frameRE().frameRustPanic.FindStringSubmatch(line); m != nil {
		p.newTrace(FrameRust)
		p.add(Frame{Path: m[1], Line: frameInt(m[2]), Column: frameInt(m[3]), Format: FrameRust})
		return
	}
	if m := frameRE().frameRustAt.FindStringSubmatch(line); m != nil {
		p.ensureTrace(FrameRust)
		p.add(Frame{Path: m[1], Line: frameInt(m[2]), Column: frameInt(m[3]), Func: p.rustFunc, Format: FrameRust})
		return
	}
	if m := frameRE().frameJS.FindStringSubmatch(line); m != nil && (m[4] != "" || frameRE().frameSourceExt.MatchString(m[2])) {
		cont = true
		if !p.prevAt || p.traceFormat != FrameJS {
			p.newTrace(FrameJS)
		}
		p.add(Frame{Path: m[2], Line: frameInt(m[3]), Column: frameInt(m[4]), Func: m[1], Format: FrameJS})
		return
	}
	if m := frameRE().frameJava.FindStringSubmatch(line); m != nil {
		cont = true
		if !p.prevAt || p.traceFormat != FrameJava {
			p.newTrace(FrameJava)
		}
		class, file := m[1], m[3]
		if frameRE().javaExternalClass.MatchString(class) {
			p.out.External++
			return
		}
		p.add(Frame{Path: javaPath(class, file), Line: frameInt(m[4]), Func: m[2], Class: class, Format: FrameJava})
		return
	}
	if m := frameRE().frameRustFunc.FindStringSubmatch(line); m != nil && p.traceFormat == FrameRust {
		// a backtrace's numbered function line: its `at` line follows
		p.rustFunc = m[1]
		return
	}
	if frameRE().frameAtLine.MatchString(line) {
		// an `at` line no pattern reads (`at Array.find (<anonymous>)`, `at Native
		// Method`) continues its trace without a frame
		return
	}
	m := frameRE().frameGeneric.FindStringSubmatch(line)
	if m == nil && p.prevAt && frameRE().frameBareAt.MatchString(line) {
		// an unindented `at` line no pattern reads, right after a frame line
		cont = true
		return
	}
	if m != nil {
		// each bare location is a trace of its own: nothing orders it against another
		p.newTrace(FrameGeneric)
		p.add(Frame{Path: m[1], Line: frameInt(m[2]), Column: frameInt(m[3]), Format: FrameGeneric})
		return
	}
}

// newTrace closes the current trace and opens one of format.
func (p *frameParser) newTrace(format string) {
	p.finish()
	p.trace++
	p.traceFormat = format
	p.traceStart = len(p.out.Frames)
	p.rustFunc = ""
}

// ensureTrace opens a trace of format unless the current one is already of it.
func (p *frameParser) ensureTrace(format string) {
	if p.trace < 0 || p.traceFormat != format {
		p.newTrace(format)
	}
}

// add keeps one frame of the current trace, or counts it as external.
func (p *frameParser) add(f Frame) {
	printed := f.Path
	f.Path = normalizeFramePath(f.Path)
	if f.Path == "" {
		return
	}
	if f.Line <= 0 || len(f.Path) > maxFramePathLen {
		p.out.Discarded++
		return
	}
	if frameRE().externalPath.MatchString(p.belowRoot(f.Path)) || (f.Format == FrameJS && !strings.Contains(printed, "://") &&
		frameRE().nodeInternal.MatchString(f.Path)) {
		p.out.External++
		return
	}
	f.Trace = p.trace
	if len(p.out.Frames) >= MaxFrames {
		p.out.Truncated = true
		// Python prints its innermost frame last: past the cap, drop the trace's
		// outermost kept frame rather than the innermost one arriving now
		if p.traceFormat != FramePython || p.traceStart >= len(p.out.Frames) {
			return
		}
		p.out.Frames = append(p.out.Frames[:p.traceStart], p.out.Frames[p.traceStart+1:]...)
	}
	p.out.Frames = append(p.out.Frames, f)
}

// belowRoot is the part of path below the first of the parser's roots that holds it,
// or path itself.
func (p *frameParser) belowRoot(path string) string {
	for _, root := range p.roots {
		if root == "" || root == "/" {
			continue
		}
		if rest, ok := strings.CutPrefix(path, root+"/"); ok {
			return rest
		}
	}
	return path
}

// underRoot reports whether path lies below one of the parser's roots: a file of the
// workspace itself, whatever its function's import path looks like.
func (p *frameParser) underRoot(path string) bool { return p.belowRoot(path) != path }

// finish numbers the current trace's depths from its innermost frame.
func (p *frameParser) finish() {
	if p.trace < 0 {
		return
	}
	frames := p.out.Frames[p.traceStart:]
	for i := range frames {
		if p.traceFormat == FramePython {
			frames[i].Depth = len(frames) - 1 - i
		} else {
			frames[i].Depth = i
		}
	}
}

// normalizeFramePath turns a printed frame path into a slash path without a URL
// scheme or a leading `./`; a token that is not a file path answers "".
func normalizeFramePath(p string) string {
	p = strings.TrimSpace(p)
	switch {
	case strings.HasPrefix(p, "file://"):
		p = strings.TrimPrefix(p, "file://")
	case strings.HasPrefix(p, "webpack://"):
		// webpack:///./src/x.ts and webpack://pkg/./src/x.ts
		p = strings.TrimPrefix(p, "webpack://")
		if i := strings.IndexByte(p, '/'); i >= 0 {
			p = p[i+1:]
		}
	}
	p = strings.ReplaceAll(p, `\`, "/")
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	if p == "" || strings.ContainsAny(p, "\x00\n") {
		return ""
	}
	return p
}

// goFuncOf reads the function a Go frame's file line belongs to from the line above
// it: `pkg.F(args...)` or `created by pkg.F in goroutine N`.
func goFuncOf(prev string) string {
	s := strings.TrimSpace(prev)
	if s == "" || strings.HasPrefix(s, "goroutine ") || frameRE().frameGoFile.MatchString(prev) {
		return ""
	}
	if rest, ok := strings.CutPrefix(s, "created by "); ok {
		s = rest
		if i := strings.Index(s, " in goroutine "); i >= 0 {
			s = s[:i]
		}
		return s
	}
	// strip the argument list: the last "(" opening a run to the end of the line
	if strings.HasSuffix(s, ")") {
		depth := 0
		for i := len(s) - 1; i >= 0; i-- {
			switch s[i] {
			case ')':
				depth++
			case '(':
				depth--
				if depth == 0 {
					return s[:i]
				}
			}
		}
	}
	return s
}

// javaPath is the repository path a Java class implies: its package as directories
// and the file the frame prints (`a.b.C$D` in `C.java` is `a/b/C.java`).
func javaPath(class, file string) string {
	pkg := ""
	if i := strings.LastIndexByte(class, '.'); i >= 0 {
		pkg = class[:i]
	}
	if pkg == "" {
		return file
	}
	return strings.ReplaceAll(pkg, ".", "/") + "/" + file
}

func frameInt(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}
