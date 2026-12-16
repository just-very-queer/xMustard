// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package evidence

import (
	"fmt"
	"strings"
	"testing"
)

// C-FRAMES.1: one fixture per format, and the bounds.

// framesOf is the (path:line func trace depth) rows of a parse, for compact asserts.
func framesOf(fs Frames) []string {
	out := make([]string, 0, len(fs.Frames))
	for _, f := range fs.Frames {
		out = append(out, fmt.Sprintf("%s:%d %s t%d d%d", f.Path, f.Line, f.Func, f.Trace, f.Depth))
	}
	return out
}

func assertFrames(t *testing.T, fs Frames, want []string) {
	t.Helper()
	got := framesOf(fs)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("frames:\n got  %q\n want %q", got, want)
	}
}

// A chained Python exception is two traces; each one's innermost frame (printed last)
// is depth 0, and the standard library's and installed packages' frames are counted
// as external and dropped.
func TestParseFramesPythonChainedException(t *testing.T) {
	text := `Traceback (most recent call last):
  File "/srv/app/pkg/store.py", line 41, in load
    return json.loads(raw)
  File "/usr/lib/python3.11/json/__init__.py", line 346, in loads
    return _default_decoder.decode(s)
json.decoder.JSONDecodeError: Expecting value: line 1 column 1 (char 0)

During handling of the above exception, another exception occurred:

Traceback (most recent call last):
  File "/srv/app/main.py", line 9, in <module>
    run()
  File "/srv/app/pkg/cli.py", line 22, in run
    cfg = store.load(path)
  File "/srv/app/.venv/lib/python3.11/site-packages/click/core.py", line 1157, in __call__
    return self.main(*args, **kwargs)
  File "/srv/app/pkg/store.py", line 44, in load
    raise ConfigError(path) from None
pkg.errors.ConfigError: /etc/app.toml
`
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{
		"/srv/app/pkg/store.py:41 load t0 d0",
		"/srv/app/main.py:9 <module> t1 d2",
		"/srv/app/pkg/cli.py:22 run t1 d1",
		"/srv/app/pkg/store.py:44 load t1 d0",
	})
	if fs.External != 2 {
		t.Fatalf("the stdlib and site-packages frames are external: %d", fs.External)
	}
	for _, f := range fs.Frames {
		if f.Format != FramePython {
			t.Fatalf("every frame is a Python frame: %+v", f)
		}
	}
}

// A Go panic: the panicking goroutine's runtime and standard-library frames are
// external, its own frames keep their functions, and every goroutine is a trace.
func TestParseFramesGoPanicWithGoroutines(t *testing.T) {
	text := `panic: runtime error: invalid memory address or nil pointer dereference [recovered]
	panic: runtime error: invalid memory address or nil pointer dereference
[signal SIGSEGV: segmentation violation code=0x1 addr=0x8 pc=0x4a2b3c]

goroutine 7 [running]:
panic({0x6a1e40?, 0x8d8a90?})
	/usr/local/go/src/runtime/panic.go:770 +0x132
example.com/gold/ratelimit.(*TokenBucket).Allow(0x0)
	/home/runner/work/gold/gold/ratelimit/bucket.go:14 +0x1c
example.com/gold/httpapi.HandleHealthCheck({0x7f1c, 0xc000}, 0xc0001)
	/home/runner/work/gold/gold/httpapi/handlers.go:7 +0x2a
net/http.HandlerFunc.ServeHTTP(0xc000010000?, {0x7f1c?, 0xc0000?}, 0x0?)
	/usr/local/go/src/net/http/server.go:2171 +0x29
created by net/http.(*Server).Serve in goroutine 1
	/usr/local/go/src/net/http/server.go:3285 +0x4b4

goroutine 1 [IO wait]:
internal/poll.runtime_pollWait(0x7f0, 0x72)
	/opt/hostedtoolcache/go/1.22.0/x64/src/runtime/netpoll.go:345 +0x85
main.main()
	/home/runner/work/gold/gold/cmd/server/main.go:31 +0x1f4
`
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{
		"/home/runner/work/gold/gold/ratelimit/bucket.go:14 example.com/gold/ratelimit.(*TokenBucket).Allow t0 d0",
		"/home/runner/work/gold/gold/httpapi/handlers.go:7 example.com/gold/httpapi.HandleHealthCheck t0 d1",
		"/home/runner/work/gold/gold/cmd/server/main.go:31 main.main t1 d0",
	})
	if fs.External != 4 {
		t.Fatalf("panic, two net/http frames and the poller are external: %d", fs.External)
	}
}

// A Rust panic with RUST_BACKTRACE=1: the `panicked at` location opens the trace as its
// innermost frame; the backtrace's own `at` lines carry the numbered line's function,
// and `/rustc/` and registry frames are external.
func TestParseFramesRustPanicWithBacktrace(t *testing.T) {
	text := `thread 'main' panicked at src/cache.rs:13:37:
attempt to subtract with overflow
stack backtrace:
   0: rust_begin_unwind
             at /rustc/90b35a6239c3d8bdabc530a6a0816f7ff89a0aaf/library/std/src/panicking.rs:665:5
   1: core::panicking::panic_fmt
             at /rustc/90b35a6239c3d8bdabc530a6a0816f7ff89a0aaf/library/core/src/panicking.rs:74:14
   2: gold::cache::LruCache::evict_oldest
             at ./src/cache.rs:13:37
   3: serde_json::de::from_str
             at /home/u/.cargo/registry/src/index.crates.io-6f17d22bba15001f/serde_json-1.0.128/src/de.rs:2676:5
   4: gold::main
             at ./src/main.rs:6:5
note: Some details are omitted, run with ` + "`RUST_BACKTRACE=full`" + ` for a verbose backtrace.
`
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{
		"src/cache.rs:13  t0 d0",
		"src/cache.rs:13 gold::cache::LruCache::evict_oldest t0 d1",
		"src/main.rs:6 gold::main t0 d2",
	})
	if fs.External != 3 {
		t.Fatalf("two /rustc/ frames and a registry frame are external: %d", fs.External)
	}
	if fs.Frames[0].Column != 37 {
		t.Fatalf("the panic location keeps its column: %+v", fs.Frames[0])
	}
	// the pre-1.73 form puts the message first
	old := ParseFrames("thread 'main' panicked at 'called `Option::unwrap()` on a `None` value', src/config.rs:10:42\n")
	assertFrames(t, old, []string{"src/config.rs:10  t0 d0"})
}

// Node prints async frames, `file://` URLs, anonymous frames and its own internals; the
// internals and node_modules are external, `at Array.find (<anonymous>)` continues the
// trace without a frame.
func TestParseFramesNodeAsyncFrames(t *testing.T) {
	text := `TypeError: Cannot read properties of undefined (reading 'path')
    at /srv/app/web/src/router.ts:8:31
    at Array.find (<anonymous>)
    at matchRoute (/srv/app/web/src/router.ts:8:17)
    at Object.<anonymous> (file:///srv/app/web/src/checkout.ts:13:10)
    at Module._compile (node:internal/modules/cjs/loader:1256:14)
    at process.processTicksAndRejections (node:internal/process/task_queues:95:5)
    at async fetchJson (/srv/app/web/src/api.ts:3:15)
    at async Promise.all (index 0)
    at async run (/srv/app/node_modules/ts-node/dist/bin.js:10:3)
`
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{
		"/srv/app/web/src/router.ts:8  t0 d0",
		"/srv/app/web/src/router.ts:8 matchRoute t0 d1",
		"/srv/app/web/src/checkout.ts:13 Object.<anonymous> t0 d2",
		"/srv/app/web/src/api.ts:3 fetchJson t0 d3",
	})
	if fs.External != 3 {
		t.Fatalf("two node: internals and one node_modules frame are external: %d", fs.External)
	}
}

// A Java exception with a `$` inner class: the class's package becomes the path's
// directories, JDK and JUnit frames are external, `... N more` and `Caused by:` are
// read, and the cause is a trace of its own.
func TestParseFramesJavaInnerClass(t *testing.T) {
	text := `Exception in thread "main" java.lang.IllegalStateException: closed
	at com.acme.store.Pool$Lease.release(Pool.java:88)
	at com.acme.store.Pool.close(Pool.java:41)
	at java.base/java.util.ArrayList.forEach(ArrayList.java:1596)
	at org.junit.jupiter.engine.execution.MethodInvocation.proceed(MethodInvocation.java:60)
	at com.acme.App.main(App.kt:12)
Caused by: java.io.IOException: broken pipe
	at com.acme.net.Conn.write(Conn.java:120)
	at java.base/java.lang.Thread.run(Native Method)
	... 3 more
`
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{
		"com/acme/store/Pool.java:88 release t0 d0",
		"com/acme/store/Pool.java:41 close t0 d1",
		"com/acme/App.kt:12 main t0 d2",
		"com/acme/net/Conn.java:120 write t1 d0",
	})
	if fs.Frames[0].Class != "com.acme.store.Pool$Lease" {
		t.Fatalf("the inner class is kept: %+v", fs.Frames[0])
	}
	if fs.External != 2 {
		t.Fatalf("the JDK and JUnit frames are external: %d", fs.External)
	}
	// The same two exceptions pasted without indentation (through chat, Markdown or a
	// log viewer): every unindented `at` frame still continues its trace, so each trace
	// keeps one innermost frame and the cause's innermost frame is depth 0 of trace 1.
	flat := ParseFrames(strings.ReplaceAll(text, "\tat ", "at "))
	assertFrames(t, flat, framesOf(fs))
	if flat.External != 2 {
		t.Fatalf("unindented: the JDK and JUnit frames are external: %d", flat.External)
	}
}

// Unindented JS frames continue their trace too, across an unindented `at` line that
// reads as no frame; a prose line starting "at" that names a location, after a frame,
// is still a location of its own.
func TestParseFramesUnindentedJSKeepsOneTrace(t *testing.T) {
	fs := ParseFrames(`TypeError: boom
at /srv/app/web/src/router.ts:8:31
at Array.find (<anonymous>)
at matchRoute (/srv/app/web/src/router.ts:8:17)
at async fetchJson (/srv/app/web/src/api.ts:3:15)
at least see notes/x.py:3 for the workaround
`)
	assertFrames(t, fs, []string{
		"/srv/app/web/src/router.ts:8  t0 d0",
		"/srv/app/web/src/router.ts:8 matchRoute t0 d1",
		"/srv/app/web/src/api.ts:3 fetchJson t0 d2",
		"notes/x.py:3  t1 d0",
	})
}

// A bare `p.ext:N[:C]` is a frame of its own trace; a host:port, a version and an
// unknown extension are not frames.
func TestParseFramesGenericLocations(t *testing.T) {
	text := `error[E0308]: mismatched types
  --> src/parser.rs:7:30
./store/retry.go:13:3: undefined: sleep
    bucket_test.go:21: Allow() = true, want false
listening on localhost:8080, python3.11:2, notes.txt:4, v1.2.3:5
`
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{
		"src/parser.rs:7  t0 d0",
		"store/retry.go:13  t1 d0",
		"bucket_test.go:21  t2 d0",
	})
	for _, f := range fs.Frames {
		if f.Format != FrameGeneric {
			t.Fatalf("a bare location is generic: %+v", f)
		}
	}
}

// A repository's own `internal/` tree is not Node's: a Go build error, a Rust
// diagnostic and a `./internal/` path each keep their frame, while a JS frame's bare
// `internal/` path (Node before 16) is Node's own source and is external.
func TestParseFramesRepositoryInternalPathsAreKept(t *testing.T) {
	text := `internal/workspaceops/task_frames.go:42:3: undefined: foo
error[E0425]: cannot find value ` + "`x`" + ` in this scope
 --> internal/a/src/lib.rs:1:1
./internal/b/run.py:7: SyntaxError
`
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{
		"internal/workspaceops/task_frames.go:42  t0 d0",
		"internal/a/src/lib.rs:1  t1 d0",
		"internal/b/run.py:7  t2 d0",
	})
	if fs.External != 0 {
		t.Fatalf("a repository's internal/ paths are not external: %d", fs.External)
	}
	node := ParseFrames(`Error: boom
    at main (/srv/app/internal/cli.js:4:9)
    at Module._compile (internal/modules/cjs/loader.js:1085:14)
    at internal/main/run_main_module.js:17:47
`)
	assertFrames(t, node, []string{"/srv/app/internal/cli.js:4 main t0 d0"})
	if node.External != 2 {
		t.Fatalf("Node's own internal/ frames are external: %d", node.External)
	}
}

// A Go module whose import path's first element starts like a standard-library root
// (`go.example.io`, `time.example`) is a module, not package go or time: its frames
// under the repository are kept, while `fmt`, `sync` and a -trimpath `go/ast` frame
// stay external. The `panic:` header line is no frame.
func TestParseFramesGoModuleNamedLikeAStdRoot(t *testing.T) {
	text := `panic: boom

goroutine 1 [running]:
fmt.Println({0xc000012345, 0x1, 0x1})
	/usr/local/go/src/fmt/print.go:314 +0x45
go.example.io/app/store.(*Store).Load(0xc000010000)
	/home/runner/work/app/app/store/store.go:23 +0x1d
sync.(*Once).Do(...)
	/usr/local/go/src/sync/once.go:74
time.example/clock.Now()
	/home/runner/work/app/app/clock/now.go:5 +0x2a
go/ast.Inspect(...)
	go/ast/walk.go:371 +0x2f
main.main()
	/home/runner/work/app/app/main.go:12 +0x25
`
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{
		"/home/runner/work/app/app/store/store.go:23 go.example.io/app/store.(*Store).Load t0 d0",
		"/home/runner/work/app/app/clock/now.go:5 time.example/clock.Now t0 d1",
		"/home/runner/work/app/app/main.go:12 main.main t0 d2",
	})
	if fs.External != 3 {
		t.Fatalf("fmt, sync and go/ast are the standard library's: %d", fs.External)
	}
}

// Text without a frame parses to an empty, non-nil list.
func TestParseFramesNoFrames(t *testing.T) {
	fs := ParseFrames("Where does Store/Capture send retries for src/lib.rs, and why is RetryWithBackoff slow?")
	if fs.Frames == nil || len(fs.Frames) != 0 || fs.External != 0 || fs.Truncated {
		t.Fatalf("no frames: %+v", fs)
	}
}

// The caps hold: at most MaxFrames frames, at most MaxFrameScanBytes read, and either
// cap sets Truncated. Past the frame cap a Python trace keeps its innermost frames.
func TestParseFramesCapsHold(t *testing.T) {
	var b strings.Builder
	for i := range 3 * MaxFrames {
		fmt.Fprintf(&b, "    at f%d (/srv/app/src/m%d.js:%d:1)\n", i, i, i+1)
	}
	fs := ParseFrames(b.String()[:min(b.Len(), MaxFrameScanBytes)])
	if len(fs.Frames) != MaxFrames || !fs.Truncated {
		t.Fatalf("frame cap: %d frames, truncated=%v", len(fs.Frames), fs.Truncated)
	}
	if fs.Frames[0].Line != 1 {
		t.Fatalf("an innermost-first trace keeps its first frames: %+v", fs.Frames[0])
	}

	b.Reset()
	b.WriteString("Traceback (most recent call last):\n")
	for i := range 2 * MaxFrames {
		fmt.Fprintf(&b, "  File \"/srv/app/m%d.py\", line %d, in f%d\n    call()\n", i, i+1, i)
	}
	fs = ParseFrames(b.String())
	if len(fs.Frames) != MaxFrames || !fs.Truncated {
		t.Fatalf("frame cap: %d frames, truncated=%v", len(fs.Frames), fs.Truncated)
	}
	last := fs.Frames[len(fs.Frames)-1]
	if last.Line != 2*MaxFrames || last.Depth != 0 {
		t.Fatalf("a Python trace keeps its innermost (last) frame at depth 0: %+v", last)
	}

	b.Reset()
	for b.Len() < 2*MaxFrameScanBytes {
		b.WriteString(strings.Repeat("x", 100) + "\n")
	}
	b.WriteString("  --> src/late.rs:1:1\n")
	fs = ParseFrames(b.String())
	if len(fs.Frames) != 0 || !fs.Truncated {
		t.Fatalf("text past the scan cap is not read: %+v", fs)
	}
}

// A path is normalized: backslashes, `./`, `file://` and `webpack://` go.
func TestParseFramesNormalizesPaths(t *testing.T) {
	fs := ParseFrames(`    at render (webpack:///./src/view.tsx:5:3)
    at C:\work\app\src\index.js:2:9
`)
	assertFrames(t, fs, []string{
		"src/view.tsx:5 render t0 d0",
		"C:/work/app/src/index.js:2  t0 d1",
	})
}

// A repository's own `pkg/mod` package is not the Go module cache: a relative build
// error and an absolute frame under a checkout keep their frames. A module-cache frame
// always carries the module's `@version` element and stays external.
func TestParseFramesRepositoryPkgModIsKept(t *testing.T) {
	text := `pkg/mod/resolve.go:12:3: undefined: x

goroutine 1 [running]:
example.com/app/pkg/mod.Resolve()
	/repo/pkg/mod/resolve.go:12 +0x1d
github.com/a/b.F()
	/home/u/go/pkg/mod/github.com/a/b@v1.2.3/x.go:5 +0x2a
golang.org/x/sync/errgroup.(*Group).Go.func1()
	/home/u/go/pkg/mod/golang.org/x/sync@v0.7.0/errgroup/errgroup.go:78 +0x56
`
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{
		"pkg/mod/resolve.go:12  t0 d0",
		"/repo/pkg/mod/resolve.go:12 example.com/app/pkg/mod.Resolve t1 d0",
	})
	if fs.External != 2 {
		t.Fatalf("the two versioned module-cache frames are external: %d", fs.External)
	}
}

// Only Node's own `internal/` sources are external in a JS frame: a Jest frame printed
// relative to rootDir (`internal/auth.test.ts`), a webpack source under `internal/` and
// a repository `.js` file outside Node's internal subtrees keep their frames.
func TestParseFramesJSRepositoryInternalIsKept(t *testing.T) {
	fs := ParseFrames(`Error: expect(received).toBe(expected)
    at Object.<anonymous> (internal/auth.test.ts:12:5)
    at render (webpack:///./internal/view.tsx:5:3)
    at check (internal/auth.test.js:7:1)
    at Module._compile (internal/modules/cjs/loader.js:1085:14)
    at processTicksAndRejections (internal/process/task_queues.js:93:5)
    at listOnTimeout (internal/timers.js:554:17)
`)
	assertFrames(t, fs, []string{
		"internal/auth.test.ts:12 Object.<anonymous> t0 d0",
		"internal/view.tsx:5 render t0 d1",
		"internal/auth.test.js:7 check t0 d2",
	})
	if fs.External != 3 {
		t.Fatalf("Node's loader, task queue and timers frames are external: %d", fs.External)
	}
}

// A standard-library Go frame with no function line above it (the first line under a
// goroutine header) is external by its GOROOT path alone, including a CI toolcache's
// versioned GOROOT.
func TestParseFramesGoStdlibWithoutAFunctionLine(t *testing.T) {
	fs := ParseFrames(`goroutine 1 [running]:
	/usr/local/go/src/runtime/proc.go:267 +0x1d

goroutine 2 [running]:
	/opt/hostedtoolcache/go/1.22.0/x64/src/runtime/proc.go:398 +0xce

goroutine 3 [running]:
	/home/runner/work/app/app/main.go:12 +0x25
`)
	assertFrames(t, fs, []string{"/home/runner/work/app/app/main.go:12  t0 d0"})
	if fs.External != 2 {
		t.Fatalf("both GOROOT frames are external by path: %d", fs.External)
	}
}

// A vendored copy of a package is outside the repository's own code (the index skips
// every vendor/ directory), so its frame is external: it must never resolve by suffix to
// the repository file it shadows.
func TestParseFramesVendoredPathsAreExternal(t *testing.T) {
	fs := ParseFrames(`/x/vendor/foo/a.go:3:1: undefined: y
vendor/github.com/x/y/a.go:7:2: cannot use z
    at f (/srv/app/vendor/lib.js:1:1)
foo/a.go:9:1: undefined: w
`)
	assertFrames(t, fs, []string{"foo/a.go:9  t0 d0"})
	if fs.External != 3 {
		t.Fatalf("three vendored frames are external: %d", fs.External)
	}
}

// A workspace that itself sits under a vendor/, node_modules/ or lib/pythonX/ directory
// (a dependency opened as the workspace to patch it) keeps its own absolute frames: the
// external patterns are tried below the root. A vendored or installed package inside
// that workspace is still external, and without the root the same frames are external.
func TestParseFramesUnderARootInsideAVendorDirectory(t *testing.T) {
	text := `Traceback (most recent call last):
  File "/home/u/vendor/app/src/main.py", line 4, in <module>
  File "/home/u/vendor/app/.venv/lib/python3.12/site-packages/click/core.py", line 9, in main
  File "/home/u/vendor/app/src/cli.py", line 7, in run
ValueError: x
    at handler (/opt/node_modules/patched/lib/h.js:2:5)
    at run (/opt/node_modules/patched/node_modules/dep/i.js:1:1)
`
	roots := []string{"/home/u/vendor/app", "/opt/node_modules/patched"}
	fs := ParseFramesUnder(text, roots)
	assertFrames(t, fs, []string{
		"/home/u/vendor/app/src/main.py:4 <module> t0 d1",
		"/home/u/vendor/app/src/cli.py:7 run t0 d0",
		"/opt/node_modules/patched/lib/h.js:2 handler t1 d0",
	})
	if fs.External != 2 {
		t.Fatalf("the virtualenv and the nested node_modules frames stay external: %d", fs.External)
	}
	if bare := ParseFrames(text); len(bare.Frames) != 0 || bare.External != 5 {
		t.Fatalf("without the root every frame is external: %+v", bare)
	}
}

// A JS/TS `at` frame printed without a column (some bundlers, older engines and
// hand-trimmed traces) is still a frame of its trace, not an `at` line read as none.
func TestParseFramesJSWithoutAColumn(t *testing.T) {
	text := `Error: boom
    at /srv/app/src/x.js:12
    at f (/srv/app/src/y.js:7)
    at async g (/srv/app/src/z.ts:3:4)
    at h (/srv/app/node_modules/dep/i.js:9)
    at 10:30
    at http://localhost:3000
    at example.com:8080
    at serve (http://localhost:3000)
`
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{
		"/srv/app/src/x.js:12  t0 d0",
		"/srv/app/src/y.js:7 f t0 d1",
		"/srv/app/src/z.ts:3 g t0 d2",
	})
	if fs.External != 1 {
		t.Fatalf("the column-less node_modules frame is counted as external: %d", fs.External)
	}
	// a column-less `at host:port` or `at HH:MM` names no source file: it is no frame
	// (the assert above lists every kept frame) and nothing was discarded
	if fs.Discarded != 0 {
		t.Fatalf("a log line is not a discarded frame: %+v", fs)
	}
	for _, f := range fs.Frames {
		if f.Format != FrameJS {
			t.Fatalf("a column-less `at` frame is a JS frame: %+v", f)
		}
	}
}

// A GOPATH-mode workspace whose own packages sit at `<root>/src/internal/...` prints
// functions whose import path starts with `internal/`, like the standard library's own
// internal packages. Below a named workspace root the frame is the workspace's; a
// standard-library function outside the root stays external, and without a root the
// function name alone still decides.
func TestParseFramesGoPathInternalUnderTheRootIsKept(t *testing.T) {
	text := `panic: boom

goroutine 1 [running]:
fmt.Println({0xc000012345, 0x1, 0x1})
	/usr/local/go/src/fmt/print.go:314 +0x45
internal/store.(*Store).Load(0xc000010000)
	/home/u/proj/src/internal/store/store.go:23 +0x1d
internal/poll.(*FD).Read(0xc000020000)
	/usr/lib/golang/src/internal/poll/fd_unix.go:164 +0x2a
main.main()
	/home/u/proj/src/cmd/app/main.go:12 +0x25
`
	fs := ParseFramesUnder(text, []string{"/home/u/proj"})
	assertFrames(t, fs, []string{
		"/home/u/proj/src/internal/store/store.go:23 internal/store.(*Store).Load t0 d0",
		"/home/u/proj/src/cmd/app/main.go:12 main.main t0 d1",
	})
	if fs.External != 2 {
		t.Fatalf("fmt and the poller outside the root are the standard library's: %d", fs.External)
	}
	if bare := ParseFrames(text); len(bare.Frames) != 1 || bare.External != 3 {
		t.Fatalf("without a root the internal/ function reads as the standard library's: %+v", bare)
	}
}

// A Go toolchain that sits below the workspace root (a root at $HOME over goenv, or a
// root over Fedora's /usr/lib/golang) is still the standard library: the root exempts
// only the function rule, and the GOROOT path rule, tried below the root, still holds.
func TestParseFramesGoToolchainUnderTheRootIsExternal(t *testing.T) {
	text := `goroutine 1 [running]:
fmt.Println({0xc000012345, 0x1, 0x1})
	/home/u/.goenv/versions/1.22.0/src/fmt/print.go:314 +0x45
runtime.gopanic({0x4a2b3c, 0xc000})
	/usr/lib/golang/src/runtime/panic.go:770 +0x132
internal/store.(*Store).Load(0xc000010000)
	/home/u/proj/src/internal/store/store.go:23 +0x1d
`
	fs := ParseFramesUnder(text, []string{"/home/u", "/usr"})
	assertFrames(t, fs, []string{
		"/home/u/proj/src/internal/store/store.go:23 internal/store.(*Store).Load t0 d0",
	})
	if fs.External != 2 {
		t.Fatalf("the goenv and /usr/lib/golang toolchain frames are external: %d", fs.External)
	}
	// with no function line either, the path alone still decides
	bare := ParseFramesUnder("goroutine 1 [running]:\n\t/usr/lib/golang/src/runtime/proc.go:267 +0x1d\n", []string{"/usr"})
	if len(bare.Frames) != 0 || bare.External != 1 {
		t.Fatalf("a /usr/lib/golang frame is external by path: %+v", bare)
	}
}

// Build-tool namespaces are not parse-time external: a Maven plugin's own
// `org.apache.maven.plugins.*` class and a Gradle class reach the resolver (whose path
// and unique-only class rules decide), while JDK and JUnit frames stay external.
func TestParseFramesJavaBuildToolNamespacesAreKept(t *testing.T) {
	fs := ParseFrames(`org.apache.maven.plugin.MojoExecutionException: boom
	at org.apache.maven.plugins.foo.MyMojo.execute(MyMojo.java:42)
	at org.gradle.api.internal.AbstractTask.run(AbstractTask.java:7)
	at java.base/java.lang.Thread.run(Thread.java:840)
	at org.junit.platform.launcher.core.Launcher.execute(Launcher.java:3)
`)
	assertFrames(t, fs, []string{
		"org/apache/maven/plugins/foo/MyMojo.java:42 execute t0 d0",
		"org/gradle/api/internal/AbstractTask.java:7 run t0 d1",
	})
	if fs.External != 2 {
		t.Fatalf("only the JDK and JUnit frames are external: %d", fs.External)
	}
}

// A frame a pattern matched but could not keep (line 0, a path past its bound) and an
// over-long line holding a location are counted, not lost silently; an over-long line
// with no location shape is not.
func TestParseFramesCountsWhatItDiscards(t *testing.T) {
	long := "/srv/app/" + strings.Repeat("d/", maxFramePathLen/2) + "x.py"
	text := "Traceback (most recent call last):\n" +
		"  File \"/srv/app/a.py\", line 0, in f\n" +
		"  File \"" + long + "\", line 3, in g\n" +
		"  File \"/srv/app/b.py\", line 4, in h\n" +
		"ValueError: x\n" +
		strings.Repeat("y", maxFrameLineLen) + " see src/late.rs:1:1\n" +
		strings.Repeat("z", maxFrameLineLen+1) + "\n"
	fs := ParseFrames(text)
	assertFrames(t, fs, []string{"/srv/app/b.py:4 h t0 d0"})
	if fs.Discarded != 2 || fs.LongLines != 1 || fs.External != 0 {
		t.Fatalf("two discarded frames and one unread location line: %+v", fs)
	}
}
