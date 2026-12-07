package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"xmustard/api-go/internal/hooks"
	"xmustard/api-go/internal/workspaceops"
)

// WS-N16 (OQ-N16 default): the daemon's operator-configurable matcher set is compiled at
// registration and read-only on the event hot path; an invalid pattern fails startup
// closed; a matcher the event declines answers empty (fail open); and the event calls
// are safe concurrently. The built-in client matchers are untouched — that is pinned by
// the existing cursor/codex/plugin tests, which this row does not change.

// matcherFixture is a minimal workspace with an API whose routes carry the given matcher
// set. It is lighter than hookFixture: no memory, no worker (these tests assert routing,
// not an answer's content).
type matcherFixture struct {
	dir, ws, token string
	srv            *httptest.Server
	set            *hooks.MatcherSet
}

func newMatcherFixture(t *testing.T, set *hooks.MatcherSet) *matcherFixture {
	t.Helper()
	f := &matcherFixture{dir: t.TempDir(), ws: "wsMatchers", set: set}
	t.Setenv("XMUSTARD_DATA_DIR", f.dir)
	t.Setenv("XMUSTARD_HOOK_BUDGET_MS", "2000")
	recs, _ := json.Marshal([]map[string]any{{"workspace_id": f.ws, "name": "matchers", "root_path": f.dir}})
	if err := os.WriteFile(filepath.Join(f.dir, "workspaces.json"), recs, 0o644); err != nil {
		t.Fatal(err)
	}
	tok, err := workspaceops.MintToken(f.dir, "matcher-agent", "proposer")
	if err != nil {
		t.Fatal(err)
	}
	f.token = tok
	mux := newGatedMux()
	registerRoutes(mux)
	registerHookRoutesWithMatchers(mux, loadConfig(), nil, nil, set)
	f.srv = httptest.NewServer(bodyLimitMiddleware(authMiddleware(serverConfig{authMode: "auto", dataDir: f.dir}, routeGateMiddleware(postureFromEnv(), mux, mux))))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *matcherFixture) post(t *testing.T, client, event, body string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", f.srv.URL+"/api/hooks/"+client+"/"+event, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b := make([]byte, 0, 256)
	buf := make([]byte, 256)
	for {
		n, err := resp.Body.Read(buf)
		b = append(b, buf[:n]...)
		if err != nil {
			break
		}
	}
	return resp.StatusCode, b
}

func preToolUseBody(root, tool string) string {
	b, _ := json.Marshal(map[string]any{"session_id": "sess-m", "cwd": root, "hook_event_name": "PreToolUse",
		"tool_name": tool, "tool_input": map[string]any{"pattern": "billing rounding", "file_path": "src/billing.go"}})
	return string(b)
}

// A call the event's compiled matcher declines answers 200 with no body: the client
// keeps its native output, exactly as for a body the service could not read.
func TestHookMatcherDeclinesACallFailOpen(t *testing.T) {
	set, err := hooks.CompileMatcherSet(`[{"client":"claude","event":"PreToolUse","matcher":"Bash|Read"}]`)
	if err != nil {
		t.Fatal(err)
	}
	f := newMatcherFixture(t, set)
	before := matcherRejected.Load()
	code, body := f.post(t, "claude", "PreToolUse", preToolUseBody(f.dir, "Grep"))
	if code != http.StatusOK || len(body) != 0 {
		t.Fatalf("declined call answered %d %q, want an empty 200", code, body)
	}
	if got := matcherRejected.Load() - before; got != 1 {
		t.Fatalf("matcher_rejected moved by %d, want 1", got)
	}
	// A tool the matcher admits is processed (its read is answered, empty here because
	// the fixture has no memory and no worker); it must not be counted as declined.
	before = matcherRejected.Load()
	if code, _ := f.post(t, "claude", "PreToolUse", preToolUseBody(f.dir, "Read")); code != http.StatusOK {
		t.Fatalf("admitted call answered %d", code)
	}
	if got := matcherRejected.Load() - before; got != 0 {
		t.Fatalf("an admitted call was counted as declined (%d)", got)
	}
}

// An event with no configured matcher matches every call, so the change is additive:
// the same fixture and request that were served before WS-N16 still are.
func TestHookMatcherUnconfiguredEventIsUnchanged(t *testing.T) {
	set, err := hooks.CompileMatcherSet(`[{"client":"claude","event":"PreToolUse","matcher":"Bash"}]`)
	if err != nil {
		t.Fatal(err)
	}
	f := newMatcherFixture(t, set)
	code, _ := f.post(t, "claude", "PostToolUse", postToolUseBash(f.dir, "sess-m", "", "go test ./...\nok\n"))
	if code != http.StatusOK {
		t.Fatalf("PostToolUse with no matcher answered %d", code)
	}
}

// The acceptance test's 1,000-hook burst: the routes register once with a compiled set
// and then serve a thousand event calls, and the process compiles no pattern after
// registration. CompiledPatterns reads the real compiles, not a timer.
func TestHookMatcherThousandHookBurstCompilesNothing(t *testing.T) {
	set, err := hooks.CompileMatcherSet(`[
		{"client":"claude","event":"PreToolUse","matcher":"Bash|Read"},
		{"client":"claude","event":"PostToolUse","matcher":"^mcp__.+$"}
	]`)
	if err != nil {
		t.Fatal(err)
	}
	f := newMatcherFixture(t, set)
	compiled := hooks.CompiledPatterns()
	const burst = 1000
	for range burst {
		if code, _ := f.post(t, "claude", "PreToolUse", preToolUseBody(f.dir, "Bash")); code != http.StatusOK {
			t.Fatalf("admitted call answered %d", code)
		}
		if code, body := f.post(t, "claude", "PreToolUse", preToolUseBody(f.dir, "Grep")); code != http.StatusOK || len(body) != 0 {
			t.Fatalf("declined call answered %d %q", code, body)
		}
	}
	if got := hooks.CompiledPatterns() - compiled; got != 0 {
		t.Fatalf("%d event calls compiled %d matcher patterns; registration must be the only compile", 2*burst, got)
	}
	if set.Len() != 2 {
		t.Fatalf("the burst changed the compiled set (%d entries)", set.Len())
	}
}

// Concurrent event calls are safe: every goroutine reads the same immutable set and
// agrees on which calls match, for both an exact-name matcher and a regexp one.
func TestHookMatcherConcurrentEventsAreSafe(t *testing.T) {
	set, err := hooks.CompileMatcherSet(`[
		{"client":"claude","event":"PreToolUse","matcher":"Bash|Read"},
		{"client":"claude","event":"PostToolUse","matcher":"^mcp__.+$"}
	]`)
	if err != nil {
		t.Fatal(err)
	}
	f := newMatcherFixture(t, set)
	var wg sync.WaitGroup
	errs := make(chan string, 32)
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for range 25 {
				// Every goroutine posts both a matching and a declined call; both must
				// answer 200 (fail open) with the right rejection accounting.
				code, _ := f.post(t, "claude", "PreToolUse", preToolUseBody(f.dir, "Bash"))
				if code != http.StatusOK {
					errs <- fmt.Sprintf("goroutine %d: admitted PreToolUse answered %d", i, code)
					return
				}
				code, body := f.post(t, "claude", "PreToolUse", preToolUseBody(f.dir, "Grep"))
				if code != http.StatusOK || len(body) != 0 {
					errs <- fmt.Sprintf("goroutine %d: declined PreToolUse answered %d %q", i, code, body)
					return
				}
				// The regexp event's admitted and declined tools share the one set.
				if code, _ := f.post(t, "claude", "PostToolUse", postToolUseBash(f.dir, "sess-m", "", "ok")); code != http.StatusOK {
					errs <- fmt.Sprintf("goroutine %d: unconfigured-tool PostToolUse answered %d", i, code)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

// An invalid pattern rejects startup: validateStartup compiles XMUSTARD_HOOK_MATCHERS and
// returns the configuration error, so the daemon never serves a route that would have to
// match every call.
func TestHookMatcherInvalidPatternFailsStartup(t *testing.T) {
	t.Setenv(hooks.MatcherEnv, `[{"client":"claude","event":"PostToolUse","matcher":"(unclosed"}]`)
	t.Setenv("XMUSTARD_DATA_DIR", t.TempDir())
	err := validateStartup(loadServerConfig(t.TempDir()))
	if err == nil || !strings.Contains(err.Error(), hooks.MatcherEnv) {
		t.Fatalf("startup accepted an invalid matcher: %v", err)
	}
}

// A valid matcher passes startup, and an unset variable is an empty set (every call).
func TestHookMatcherStartupAcceptsValidAndUnset(t *testing.T) {
	t.Setenv("XMUSTARD_DATA_DIR", t.TempDir())
	for _, spec := range []string{"", `[{"client":"claude","event":"PostToolUse","matcher":"Bash|Read"}]`} {
		t.Setenv(hooks.MatcherEnv, spec)
		if err := validateStartup(loadServerConfig(t.TempDir())); err != nil {
			t.Fatalf("startup refused %q: %v", spec, err)
		}
	}
}
