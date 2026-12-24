package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xmustard/api-go/internal/mcpserver"
	"xmustard/api-go/internal/modelrelay"
	"xmustard/api-go/internal/openaifake"
	"xmustard/api-go/internal/redact"
)

const apiToken = "test-api-token-000001"

// fakeAPI answers what the MCP server asks of the HTTP API. The MCP endpoint in front of
// it is the real one, so the client is tested against the shipped contract.
type fakeAPI struct {
	mu    sync.Mutex
	calls []mcpserver.Request
	hold  bool
}

func (f *fakeAPI) Do(ctx context.Context, req mcpserver.Request) (*mcpserver.APIResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	hold := f.hold && strings.Contains(req.Path, "search")
	f.mu.Unlock()
	if hold {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &mcpserver.APIResponse{Status: 200, Header: http.Header{}, Body: `{"served":"` + strings.SplitN(req.Path, "?", 2)[0] + `"}`}, nil
}

func (f *fakeAPI) paths() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, c := range f.calls {
		b.WriteString(c.Method + " " + c.Path + "\n")
	}
	return b.String()
}

type fixture struct {
	t      *testing.T
	dir    string
	api    *fakeAPI
	server *XMustard
	model  *openaifake.Server
	relay  *modelrelay.Client
	events []Event
	forget func() // makes the API forget its MCP sessions
}

func newFixture(t *testing.T, readOnly bool, script openaifake.Script) *fixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fx := &fixture{t: t, dir: dir, api: &fakeAPI{}}
	endpoint := func() *mcpserver.StreamableHTTP {
		return mcpserver.NewStreamableHTTP(mcpserver.HTTPOptions{
			Owner: func(*http.Request) string { return "one" },
			Open: func(r *http.Request) (*mcpserver.Server, error) {
				ro, err := mcpserver.ParseMode(r.URL.Query().Get("mode"))
				return mcpserver.New(mcpserver.Options{Backend: fx.api, WorkspaceID: r.URL.Query().Get("workspace"), ReadOnly: ro,
					Getenv: func(string) string { return "" }}), err
			}})
	}
	var mu sync.Mutex
	mcp := endpoint()
	fx.forget = func() { mu.Lock(); mcp = endpoint(); mu.Unlock() }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiToken {
			http.Error(w, `{"error":"unauthorized"}`, 401)
			return
		}
		if r.URL.Path == "/api/workspaces" {
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{"workspace_id": "outer", "root_path": filepath.Dir(dir)}, {"workspace_id": "ws1", "root_path": dir}, {"workspace_id": "gone", "root_path": "/no/such/dir"}})
			return
		}
		mu.Lock()
		h := mcp
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	if fx.server, err = Connect(context.Background(), XMustardConfig{BaseURL: srv.URL + "/", Token: apiToken, Root: dir, ReadOnly: readOnly}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fx.server.Close)
	if fx.model, err = openaifake.Start(script); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fx.model.Close)
	if fx.relay, err = modelrelay.New(modelrelay.Config{BaseURL: fx.model.BaseURL()}); err != nil {
		t.Fatal(err)
	}
	return fx
}

func (fx *fixture) config() Config {
	return Config{Model: fx.relay, Orchestrator: "big", Server: fx.server, Root: fx.dir,
		Emit: func(e Event) error { fx.events = append(fx.events, e); return nil }}
}

func (fx *fixture) run(ctx context.Context, cfg Config) Result {
	fx.t.Helper()
	res, err := Run(ctx, cfg, "fix the test")
	if err != nil {
		fx.t.Fatal(err)
	}
	last := fx.events[len(fx.events)-1]
	if last.Type != EventOutcome || last.Outcome != res.Outcome {
		fx.t.Fatalf("the last event is %+v, the outcome %s", last, res.Outcome)
	}
	return res
}

func (fx *fixture) write(name, body string) {
	fx.t.Helper()
	p := filepath.Join(fx.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		fx.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		fx.t.Fatal(err)
	}
}

// lastTool is the content of the last tool message the model received.
func (fx *fixture) lastTool() string {
	fx.t.Helper()
	reqs := fx.model.Requests()
	msgs := reqs[len(reqs)-1].Messages()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "tool" {
			return msgs[i].Content
		}
	}
	fx.t.Fatal("no tool message")
	return ""
}

func call(id, name, args string) openaifake.Event {
	return openaifake.Event{ToolCall: &openaifake.ToolCall{ID: id, Name: name, Arguments: args, SplitBytes: 5}}
}

func calls(evs ...openaifake.Event) openaifake.Turn {
	for i := range evs {
		evs[i].ToolCall.Index = i
	}
	return openaifake.Turn{Events: append(evs, openaifake.Event{Finish: "tool_calls"}, openaifake.Event{Usage: &openaifake.Usage{Prompt: 100, Completion: 10}})}
}

func answer(s string) openaifake.Turn {
	return openaifake.Turn{Events: []openaifake.Event{{Text: s}, {Finish: "stop"}, {Usage: &openaifake.Usage{Prompt: 100, Cached: 50, Completion: 10}}}}
}

func TestScriptedTaskCompletes(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {
		calls(call("1", "search", `{"q":"add"}`), call("2", "read", `{"path":"add.txt"}`)),
		calls(call("3", "edit", `{"path":"add.txt","old_string":"a - b","new_string":"a + b"}`)),
		calls(call("4", "bash", `{"command":"cat add.txt"}`)),
		answer("Fixed."),
	}})
	fx.write("add.txt", "é a - b\n")
	res := fx.run(context.Background(), fx.config())
	if res.Outcome != Completed || res.Text != "Fixed." || strings.Join(res.Changed, ",") != "add.txt" {
		t.Fatalf("%+v", res)
	}
	if b, _ := os.ReadFile(filepath.Join(fx.dir, "add.txt")); string(b) != "é a + b\n" {
		t.Fatalf("file %q", b)
	}
	if got := fx.lastTool(); got != "é a + b\n[exit 0]" {
		t.Fatalf("bash result %q", got)
	}
	reqs := fx.model.Requests()
	first := reqs[0].Messages()
	if len(first) != 3 || first[0].Content != orchestratorPrompt || !strings.Contains(first[1].Content, "<ground>") ||
		!strings.Contains(first[1].Content, "<recall>") || first[2].Content != "fix the test" {
		t.Fatalf("first request: %+v", first)
	}
	last := reqs[3].Messages()
	for i, m := range first { // the prefix never changes, so the endpoint can cache it
		if last[i].Content != m.Content {
			t.Fatalf("message %d changed between requests", i)
		}
	}
	if last[3].ToolCalls[1].Function.Name != "read" || last[5].ToolCallID != "2" || last[5].Content != "é a - b\n" {
		t.Fatalf("history: %+v", last[3:6])
	}
	if p := fx.api.paths(); strings.Count(p, "/session-grounding") != 1 || strings.Count(p, "/context/active") != 1 || !strings.Contains(p, "ws1") || strings.Contains(p, "outer") {
		t.Fatalf("API calls:\n%s", p)
	}
	if len(res.Usage) != 4 || res.Usage[3].CachedInput != 50 || res.Usage[0].Role != "orchestrator" || res.Usage[0].Estimated {
		t.Fatalf("usage %+v", res.Usage)
	}
}

func TestToolTable(t *testing.T) {
	nine := "ground recall remember verify search explain impact diagnostics why_failed"
	for _, ro := range []bool{false, true} {
		fx := newFixture(t, ro, openaifake.Script{"big": {calls(call("1", "bash", `{"command":"touch x"}`)), answer("ok")}})
		cfg := fx.config()
		cfg.ReadOnly = ro
		fx.run(context.Background(), cfg)
		got := strings.Join(fx.model.Requests()[0].ToolNames(), " ")
		want := nine + " read list edit bash"
		if ro {
			want = "ground recall search explain impact diagnostics why_failed read list"
		}
		if got != want {
			t.Errorf("read-only %v: tools %q, want %q", ro, got, want)
		}
		if _, err := os.Stat(filepath.Join(fx.dir, "x")); (err == nil) == ro {
			t.Errorf("read-only %v: the bash call ran %v", ro, err == nil)
		}
	}
}

func TestBadCallsAreAnsweredNotFatal(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {
		calls(call("1", "read", `{"path":`), call("2", "nope", `{}`), call("3", "read", `[]`), call("4", "read", `{"path":5}`),
			call("5", "bash", `{"command":"git push"}`), call("6", "edit", "{\"path\":\"n\",\"old_string\":\"\",\"new_string\":\"\xff\"}")),
		answer("gave up"),
	}})
	if res := fx.run(context.Background(), fx.config()); res.Outcome != Completed {
		t.Fatalf("%+v", res)
	}
	var fails int
	for _, e := range fx.events {
		if e.Type == EventToolResult && !*e.OK {
			fails++
		}
	}
	msgs := fx.model.Requests()[1].Messages()
	if fails != 6 || msgs[3].ToolCalls[0].Function.Arguments != "{}" || !strings.Contains(msgs[8].Content, "refused") {
		t.Fatalf("%d failures; %+v", fails, msgs[3:])
	}
	if _, err := os.Stat(filepath.Join(fx.dir, "n")); err == nil {
		t.Fatal("an edit with broken text was written")
	}
}

func TestTerminalOutcomes(t *testing.T) {
	loop := func() []openaifake.Turn {
		var out []openaifake.Turn
		for range 10 {
			out = append(out, calls(call("1", "list", `{}`)))
		}
		return out
	}
	for name, tc := range map[string]struct {
		turns   []openaifake.Turn
		set     func(*Config)
		want    Outcome
		failure modelrelay.Class
		reqs    int
	}{
		"step cap": {loop(), func(c *Config) { c.MaxSteps = 3 }, StepCap, "", 3},
		"token cap": {[]openaifake.Turn{{Events: []openaifake.Event{call("1", "list", `{}`), {Finish: "tool_calls"}, {Usage: &openaifake.Usage{Prompt: 49_990, Completion: 9}}}}, answer("over")},
			func(c *Config) { c.MaxTokens = 50_000 }, TokenCap, "", 1},
		"cut stream":   {[]openaifake.Turn{{Events: []openaifake.Event{{Text: "Done."}}, Cut: true}}, nil, Failed, modelrelay.Network, 1},
		"no finish":    {[]openaifake.Turn{{Events: []openaifake.Event{{Text: "Done."}}}}, nil, Failed, modelrelay.Protocol, 1},
		"rate limit":   {[]openaifake.Turn{{Status: 429, Headers: map[string]string{"Retry-After": "301"}}, answer("a retry")}, nil, Failed, modelrelay.RateLimit, 1},
		"empty answer": {[]openaifake.Turn{{Events: []openaifake.Event{{Finish: "stop"}}}}, nil, Failed, modelrelay.Protocol, 1},
		"output limit": {[]openaifake.Turn{{Events: []openaifake.Event{call("1", "bash", `{"command":"touch x"}`), {Finish: "length"}}}}, nil, OutputLimit, "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, false, openaifake.Script{"big": tc.turns})
			cfg := fx.config()
			if tc.set != nil {
				tc.set(&cfg)
			}
			res := fx.run(context.Background(), cfg)
			n := len(fx.model.Requests())
			if res.Outcome != tc.want || res.Failure != tc.failure || n != tc.reqs || len(res.Usage) != n {
				t.Fatalf("%+v after %d requests", res, n)
			}
			if _, err := os.Stat(filepath.Join(fx.dir, "x")); err == nil {
				t.Fatal("a call from a cut answer ran")
			}
		})
	}
}

func TestTokenCapStopsBeforeTheRequest(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {answer("never")}})
	cfg := fx.config()
	cfg.MaxTokens = 10
	if res := fx.run(context.Background(), cfg); res.Outcome != TokenCap || len(fx.model.Requests()) != 0 {
		t.Fatalf("%+v, %d requests", res, len(fx.model.Requests()))
	}
}

func TestCancel(t *testing.T) {
	t.Run("in a stream", func(t *testing.T) {
		fx := newFixture(t, false, openaifake.Script{"big": {{Events: []openaifake.Event{{Text: "thinking"}}, Hold: true}}})
		ctx, cancel := context.WithCancel(context.Background())
		cfg := fx.config()
		emit := cfg.Emit
		cfg.Emit = func(e Event) error {
			if e.Type == EventTextDelta {
				cancel()
			}
			return emit(e)
		}
		if res := fx.run(ctx, cfg); res.Outcome != Cancelled {
			t.Fatalf("%+v", res)
		}
		select {
		case <-fx.model.Gone:
		case <-time.After(5 * time.Second):
			t.Fatal("the model connection stayed open")
		}
	})
	for name, c := range map[string]openaifake.Event{
		"in bash":           call("1", "bash", `{"command":"sleep 60 & sleep 60"}`),
		"in an API request": call("1", "search", `{"q":"x"}`),
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, false, openaifake.Script{"big": {calls(c)}})
			fx.api.hold = true
			ctx, cancel := context.WithCancel(context.Background())
			cfg := fx.config()
			emit := cfg.Emit
			cfg.Emit = func(e Event) error {
				if e.CallID == "1" && e.Type == EventToolCall {
					time.AfterFunc(200*time.Millisecond, cancel)
				}
				return emit(e)
			}
			began := time.Now()
			if res := fx.run(ctx, cfg); res.Outcome != Cancelled {
				t.Fatalf("%+v", res)
			}
			if d := time.Since(began); d > 4*time.Second {
				t.Fatalf("the cancel took %s", d)
			}
		})
	}
}

func TestEmitErrorEndsTheRun(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {answer("a"), answer("b")}})
	cfg := fx.config()
	cfg.Emit = func(e Event) error {
		if e.Type == EventTextDelta {
			return errors.New("closed pipe")
		}
		return nil
	}
	res, err := Run(context.Background(), cfg, "x")
	if err != nil || res.Outcome != Failed || !strings.Contains(res.Detail, "closed pipe") {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestSecretsStayOut(t *testing.T) {
	const key = "test-model-key-123456"
	fx := newFixture(t, false, openaifake.Script{"big": {calls(call("1", "read", `{"path":"a.txt"}`), call("2", "read", `{"path":".env"}`)), answer("ok")}})
	fx.write("a.txt", "value "+key+" end\n")
	fx.write(".env", "X=1\n")
	cfg := fx.config()
	cfg.Secrets = []redact.EnvSecret{{Name: "XMUSTARD_MODEL_API_KEY", Value: key}}
	fx.run(context.Background(), cfg)
	ev, _ := json.Marshal(fx.events)
	body := string(fx.model.Requests()[1].Body)
	if strings.Contains(string(ev), key) || strings.Contains(body, key) || !strings.Contains(body, "[REDACTED:env:XMUSTARD_MODEL_API_KEY]") {
		t.Fatalf("the key was not removed: %s", body)
	}
	if !strings.Contains(fx.lastTool(), "credentials file") {
		t.Fatalf(".env was read: %q", fx.lastTool())
	}
}

func TestResultsAreBounded(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {
		calls(call("1", "bash", `{"command":"echo first; head -c 300000 /dev/zero | tr '\\0' x; echo; echo last; exit 3"}`)),
		calls(call("2", "read", `{"path":"long.txt"}`)),
		calls(call("3", "read", `{"path":"lines.txt","offset":3,"limit":2}`)),
		answer("ok")}})
	fx.write("long.txt", strings.Repeat("é", 40<<10))
	fx.write("lines.txt", "1\n2\n3\n4\n5\n")
	fx.run(context.Background(), fx.config())
	reqs := fx.model.Requests()
	get := func(i int) string { m := reqs[i].Messages(); return m[len(m)-1].Content }
	if s := get(1); len(s) > maxToolResult || !strings.HasPrefix(s, "first\n") || !strings.HasSuffix(s, "last\n[exit 3]") || !strings.Contains(s, "left out") {
		t.Errorf("bash result of %d bytes: %.80q ... %q", len(s), s, s[len(s)-40:])
	}
	if s := get(2); len(s) > maxToolResult || !strings.Contains(s, "cut at") || strings.Contains(s, "\uFFFD") {
		t.Errorf("read result of %d bytes", len(s))
	}
	if s := get(3); s != "3\n4\n[more lines follow; read on with offset 5]" {
		t.Errorf("window %q", s)
	}
}

func TestSessionIsReopened(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {answer("x")}})
	fx.forget()
	out, isErr, err := fx.server.Call(context.Background(), "search", json.RawMessage(`{"q":"x"}`))
	if err != nil || isErr || !strings.Contains(out, "served") {
		t.Fatalf("%q %v %v", out, isErr, err)
	}
}

func TestConnectErrorsDoNotQuoteTheToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"error":"unauthorized"}`, 401) }))
	defer srv.Close()
	for _, base := range []string{srv.URL, "http://127.0.0.1:1", "nonsense", "http://u:" + apiToken + "@h"} {
		_, err := Connect(context.Background(), XMustardConfig{BaseURL: base, Token: apiToken, Root: t.TempDir()})
		if err == nil || strings.Contains(err.Error(), apiToken) {
			t.Errorf("%v", err)
		}
	}
}
