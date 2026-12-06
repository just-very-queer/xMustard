package hooks

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// WS-N16 (OQ-N16 default): a user-configurable matcher is parsed and compiled once, at
// registration, and the compiled value is what an event reads. These tests pin the
// syntax, the refusals, the compile-once acceptance and the concurrent read safety; the
// route-level burst test lives beside the service (cmd/xmustard-api).

func TestCompileMatcherSyntax(t *testing.T) {
	cases := []struct {
		pattern string
		tool    string
		want    bool
	}{
		{"", "anything", true},    // empty matches every call
		{"   ", "anything", true}, // whitespace is empty
		{"*", "anything", true},   // '*' matches every call
		{"Bash", "Bash", true},    // a single exact name
		{"Bash", "bash", false},   // exact names are case sensitive
		{"Bash|apply_patch", "apply_patch", true},
		{"Bash|apply_patch", "Read", false},
		{"mcp__xmustard__recall", "mcp__xmustard__recall", true},
		{"MCP:recall", "MCP:recall", true},       // Cursor's namespaced name
		{"^mcp__.+$", "mcp__server__tool", true}, // an anchored regexp
		{"^mcp__.+$", "MCP:recall", false},
		{"Read|^mcp__.+", "mcp__a__b", true}, // '^' is not a name byte, so the whole pattern is a regexp
	}
	for _, c := range cases {
		m, err := CompileMatcher(c.pattern)
		if err != nil {
			t.Fatalf("CompileMatcher(%q): %v", c.pattern, err)
		}
		if got := m.Matches(c.tool); got != c.want {
			t.Errorf("matcher %q on %q = %v, want %v", c.pattern, c.tool, got, c.want)
		}
	}
}

func TestCompileMatcherRejectsInvalidPatterns(t *testing.T) {
	for _, pattern := range []string{
		"(unclosed",                          // an invalid regexp
		"a(?=b)",                             // lookahead, which RE2 does not support
		"Bash|",                              // an empty alternative is a mistake, not a wildcard
		"|Bash",                              // the same, on the other side
		"[a-z",                               // an unterminated class
		strings.Repeat("a", maxMatcherLen+1), // over the length cap
	} {
		if _, err := CompileMatcher(pattern); err == nil {
			t.Errorf("CompileMatcher(%q) accepted an invalid pattern", pattern)
		}
	}
}

// A matcher that is neither a name list nor a regexp is refused rather than treated as
// a name: "has space" cannot be a tool name, so it is a mistake.
func TestCompileMatcherRefusesANonNameWithoutMeta(t *testing.T) {
	if _, err := CompileMatcher("has space"); err == nil {
		t.Fatal("a pattern with a space and no regexp metacharacter was accepted")
	}
}

func TestCompileMatcherSetEmptyMatchesEveryCall(t *testing.T) {
	for _, spec := range []string{"", "   "} {
		set, err := CompileMatcherSet(spec)
		if err != nil {
			t.Fatalf("CompileMatcherSet(%q): %v", spec, err)
		}
		if !set.Matches("claude", "PostToolUse", "Bash") || set.Len() != 0 {
			t.Errorf("an empty set does not match every call (%d entries)", set.Len())
		}
	}
	var zero MatcherSet // the zero value also matches everything
	if !zero.Matches("codex", "PreToolUse", "Bash") {
		t.Error("the zero MatcherSet does not match every call")
	}
}

func TestCompileMatcherSetPerEvent(t *testing.T) {
	set, err := CompileMatcherSet(`[
		{"client":"claude","event":"PostToolUse","matcher":"Bash|Read"},
		{"client":"codex","event":"PreToolUse","matcher":"^apply_patch$"}
	]`)
	if err != nil {
		t.Fatal(err)
	}
	if set.Len() != 2 {
		t.Fatalf("Len = %d, want 2", set.Len())
	}
	cases := []struct {
		client, event, tool string
		want                bool
	}{
		{"claude", "PostToolUse", "Bash", true},
		{"claude", "PostToolUse", "Read", true},
		{"claude", "PostToolUse", "Grep", false},
		{"claude", "PreToolUse", "Grep", true}, // an unconfigured event matches every call
		{"codex", "PreToolUse", "apply_patch", true},
		{"codex", "PreToolUse", "Bash", false},
		{"codex", "PostToolUse", "Bash", true}, // unconfigured for codex
	}
	for _, c := range cases {
		if got := set.Matches(c.client, c.event, c.tool); got != c.want {
			t.Errorf("Matches(%s,%s,%s) = %v, want %v", c.client, c.event, c.tool, got, c.want)
		}
	}
}

// Several entries for one event are OR'd, the way one client's hooks.json may hold
// several matcher groups for the same event.
func TestCompileMatcherSetEntriesAreOr(t *testing.T) {
	set, err := CompileMatcherSet(`[
		{"client":"claude","event":"PostToolUse","matcher":"Bash"},
		{"client":"claude","event":"PostToolUse","matcher":"^mcp__.+$"}
	]`)
	if err != nil {
		t.Fatal(err)
	}
	if !set.Matches("claude", "PostToolUse", "Bash") || !set.Matches("claude", "PostToolUse", "mcp__s__t") {
		t.Fatal("two groups on one event are not OR'd")
	}
	if set.Matches("claude", "PostToolUse", "Read") {
		t.Fatal("a tool neither group matches passed")
	}
}

// The shared handler's name may stand in for the client's own event name (Cursor's
// postToolUse is the PostToolUse handler).
func TestCompileMatcherSetAcceptsTheHandlerName(t *testing.T) {
	set, err := CompileMatcherSet(`[{"client":"cursor","event":"PostToolUse","matcher":"MCP:.+"}]`)
	if err != nil {
		t.Fatal(err)
	}
	if !set.Matches("cursor", "postToolUse", "MCP:recall") {
		t.Fatal("a handler name did not reach Cursor's own event")
	}
}

func TestCompileMatcherSetRefusals(t *testing.T) {
	cases := map[string]string{
		"unknown client":     `[{"client":"emacs","event":"PostToolUse","matcher":"Bash"}]`,
		"unknown event":      `[{"client":"claude","event":"NoSuchEvent","matcher":"Bash"}]`,
		"no event":           `[{"client":"claude","event":"","matcher":"Bash"}]`,
		"matcher on no-tool": `[{"client":"claude","event":"SessionStart","matcher":"Bash"}]`,
		"invalid pattern":    `[{"client":"claude","event":"PostToolUse","matcher":"(unclosed"}]`,
		"not json":           `{"client":"claude"}`,
		"unknown field":      `[{"client":"claude","event":"PostToolUse","matcher":"Bash","extra":1}]`,
		"trailing value":     `[] []`,
	}
	for name, spec := range cases {
		if _, err := CompileMatcherSet(spec); err == nil {
			t.Errorf("%s: %q was accepted", name, spec)
		}
	}
}

// The acceptance test's compile-once half: registration is the only place a pattern is
// parsed, so a burst of Matches calls compiles nothing. CompiledPatterns counts the
// real compiles, and the burst's allocations are bounded to regexp's own lazy state (a
// compiled regexp may allocate once on its first match, then never again).
func TestMatcherSetCompilesOnlyAtRegistration(t *testing.T) {
	before := CompiledPatterns()
	set, err := CompileMatcherSet(`[{"client":"claude","event":"PostToolUse","matcher":"^mcp__.+$"}]`)
	if err != nil {
		t.Fatal(err)
	}
	if got := CompiledPatterns() - before; got != 1 {
		t.Fatalf("registration compiled %d patterns, want 1", got)
	}
	compiled := CompiledPatterns()
	const burst = 1000
	for range burst {
		if !set.Matches("claude", "PostToolUse", "mcp__xmustard__recall") {
			t.Fatal("a compiled matcher stopped matching")
		}
	}
	if got := CompiledPatterns() - compiled; got != 0 {
		t.Fatalf("%d Matches calls compiled %d patterns", burst, got)
	}
	// A warm burst allocates nothing per call.
	if allocs := testing.AllocsPerRun(100, func() { set.Matches("claude", "PostToolUse", "mcp__xmustard__recall") }); allocs != 0 {
		t.Fatalf("a warm Matches call allocated %.1f objects", allocs)
	}
}

// Concurrent Matches calls read the same immutable set without a lock and agree.
func TestMatcherSetConcurrentMatches(t *testing.T) {
	set, err := CompileMatcherSet(`[
		{"client":"claude","event":"PostToolUse","matcher":"Bash|Read"},
		{"client":"codex","event":"PreToolUse","matcher":"^apply_patch$"}
	]`)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for range 16 {
		wg.Go(func() {
			for i := range 1000 {
				want := i%2 == 0
				tool := "Bash"
				if !want {
					tool = "Grep"
				}
				if got := set.Matches("claude", "PostToolUse", tool); got != want {
					errs <- fmt.Sprintf("Matches(%s) = %v, want %v", tool, got, want)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}
