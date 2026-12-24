package agentloop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/modelrelay"
	"xmustard/api-go/internal/openaifake"
)

func (fx *fixture) session(cfg Config) *Session {
	fx.t.Helper()
	s, err := NewSession(cfg)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(s.Close)
	return s
}

func (fx *fixture) turn(ctx context.Context, s *Session, text string, want Outcome) Result {
	fx.t.Helper()
	res, err := s.Turn(ctx, text)
	if err != nil || res.Outcome != want {
		fx.t.Fatalf("turn %q: %+v %v, want %s", text, res, err, want)
	}
	return res
}

// sendable fails when an endpoint would reject the last request's history, and returns it.
func (fx *fixture) sendable() []openaifake.Message {
	fx.t.Helper()
	reqs := fx.model.Requests()
	msgs := reqs[len(reqs)-1].Messages()
	for i, m := range msgs {
		for k, c := range m.ToolCalls {
			if at := i + 1 + k; at >= len(msgs) || msgs[at].Role != "tool" || msgs[at].ToolCallID != c.ID {
				fx.t.Fatalf("call %s of message %d has no result in %+v", c.ID, i, msgs)
			}
		}
		if m.Role == "assistant" && m.Content == "" && len(m.ToolCalls) == 0 {
			fx.t.Fatalf("message %d is empty", i)
		}
	}
	return msgs
}

func roles(msgs []openaifake.Message) string {
	var out []string
	for _, m := range msgs {
		out = append(out, m.Role)
	}
	return strings.Join(out, " ")
}

// cancelOn cancels the turn on the first event that matches.
func cancelOn(cfg *Config, match func(Event) bool) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	emit := cfg.Emit
	cfg.Emit = func(e Event) error {
		if match(e) {
			cancel()
		}
		return emit(e)
	}
	return ctx
}

func TestTurnsShareTheFirstTurnContext(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {
		calls(call("1", "list", `{}`)), answer("One."), answer("Two."), answer("Three.")}})
	s := fx.session(fx.config())
	first := fx.turn(context.Background(), s, "first", Completed)
	fx.turn(context.Background(), s, "second", Completed)
	third := fx.turn(context.Background(), s, "third", Completed)
	msgs := fx.sendable()
	if got := roles(msgs); got != "system user user assistant tool assistant user assistant user" || msgs[5].Content != "One." || msgs[8].Content != "third" {
		t.Fatalf("%s: %+v", got, msgs)
	}
	if p := fx.api.paths(); strings.Count(p, "/session-grounding") != 1 || strings.Count(p, "/context/active") != 1 {
		t.Fatalf("API calls:\n%s", p)
	}
	// each request starts with the bytes of the one before, up to the end of its messages
	reqs := fx.model.Requests()
	for i := 1; i < len(reqs); i++ {
		prev, _, _ := strings.Cut(string(reqs[i-1].Body), `],"tools":`)
		if !strings.HasPrefix(string(reqs[i].Body), prev) {
			t.Fatalf("request %d does not extend request %d", i, i-1)
		}
	}
	if len(first.Usage) != 2 || len(third.Usage) != 1 || len(s.Usage()) != 4 {
		t.Fatalf("usage rows: %d, %d, %d", len(first.Usage), len(third.Usage), len(s.Usage()))
	}
	var marks []string
	for _, e := range fx.events {
		if e.Turn != 0 {
			marks = append(marks, e.Type)
		}
	}
	if got := strings.Join(marks, " "); got != "turn_start turn_end turn_start turn_end turn_start turn_end" {
		t.Fatalf("markers %q", got)
	}
}

func TestStepCapIsPerTurnAndTokenCapPerSession(t *testing.T) {
	list := func() openaifake.Turn { return calls(call("1", "list", `{}`)) } // 110 tokens
	fx := newFixture(t, false, openaifake.Script{"big": {list(), list(), list(), answer("ok")}})
	cfg := fx.config()
	cfg.MaxSteps = 2
	s := fx.session(cfg)
	fx.turn(context.Background(), s, "a", StepCap)
	if res := fx.turn(context.Background(), s, "go on", Completed); len(res.Usage) != 2 {
		t.Fatalf("%+v", res)
	}
	fx.sendable()
	s.a.cfg.MaxTokens = s.a.tokens + 10
	fx.turn(context.Background(), s, "more", TokenCap)
	fx.turn(context.Background(), s, "more", TokenCap)
}

func TestCancelledTurnLeavesASendableHistory(t *testing.T) {
	t.Run("between calls", func(t *testing.T) {
		fx := newFixture(t, false, openaifake.Script{"big": {
			calls(call("1", "bash", `{"command":"echo done"}`), call("2", "bash", `{"command":"echo started; sleep 60"}`), call("3", "bash", `{"command":"touch x"}`)),
			answer("ok")}})
		cfg := fx.config()
		ctx, cancel := context.WithCancel(context.Background())
		emit := cfg.Emit
		cfg.Emit = func(e Event) error {
			if e.Type == EventToolCall && e.CallID == "2" {
				time.AfterFunc(300*time.Millisecond, cancel)
			}
			return emit(e)
		}
		s := fx.session(cfg)
		fx.turn(ctx, s, "first", Cancelled)
		fx.turn(context.Background(), s, "second", Completed)
		msgs := fx.sendable()
		if got := roles(msgs); got != "system user user assistant tool tool tool user user" {
			t.Fatal(got)
		}
		if msgs[4].Content != "done\n[exit 0]" || !strings.HasPrefix(msgs[5].Content, "started\n[cancelled]") || !strings.HasSuffix(msgs[5].Content, callInterrupted) ||
			msgs[6].Content != callNotRun || msgs[7].Content != turnCancelled {
			t.Fatalf("%+v", msgs[4:])
		}
		if _, err := os.Stat(filepath.Join(fx.dir, "x")); err == nil {
			t.Fatal("a call ran after the cancel")
		}
	})
	t.Run("in a stream", func(t *testing.T) {
		fx := newFixture(t, false, openaifake.Script{"big": {
			{Events: []openaifake.Event{{Text: "half an ans"}, call("1", "list", `{}`)}, Hold: true}, answer("ok")}})
		cfg := fx.config()
		ctx := cancelOn(&cfg, func(e Event) bool { return e.Type == EventTextDelta })
		s := fx.session(cfg)
		fx.turn(ctx, s, "first", Cancelled)
		fx.turn(context.Background(), s, "second", Completed)
		if got := roles(fx.sendable()); got != "system user user user user" {
			t.Fatal(got)
		}
	})
	t.Run("in a helper", func(t *testing.T) {
		fx := newFixture(t, false, openaifake.Script{
			"big":   {calls(call("1", "task", `{"role":"locate","brief":"Find where the total is computed and report the line."}`)), answer("ok")},
			"small": {{Events: []openaifake.Event{{Text: "looking"}}, Hold: true}}})
		cfg := fx.config()
		cfg.Sister = "small"
		ctx := cancelOn(&cfg, func(e Event) bool { return e.Type == EventTextDelta && e.Role == "locate" })
		s := fx.session(cfg)
		fx.turn(ctx, s, "first", Cancelled)
		fx.turn(context.Background(), s, "second", Completed)
		if msgs := fx.sendable(); !strings.Contains(msgs[4].Content, `"status":"cancelled"`) {
			t.Fatalf("%+v", msgs[4])
		}
	})
	t.Run("while the context is fetched", func(t *testing.T) {
		fx := newFixture(t, false, openaifake.Script{"big": {answer("ok")}})
		cfg := fx.config()
		ctx := cancelOn(&cfg, func(e Event) bool { return e.Type == EventToolCall && e.Tool == "ground" })
		s := fx.session(cfg)
		fx.turn(ctx, s, "first", Cancelled)
		fx.turn(context.Background(), s, "second", Completed)
		msgs := fx.sendable()
		if got := roles(msgs); got != "system user user user user" || !strings.Contains(msgs[1].Content, "session-grounding") || msgs[2].Content != "first" {
			t.Fatalf("%s: %+v", got, msgs)
		}
	})
}

func TestFailedCallLeavesTheSessionUsable(t *testing.T) {
	for name, bad := range map[string]openaifake.Turn{
		"auth": {Status: 401}, "bad request": {Status: 400}, // the next two ask for a longer wait than a retry takes
		"rate limit": {Status: 429, Headers: map[string]string{"Retry-After": "999"}}, "server": {Status: 503, Headers: map[string]string{"Retry-After": "999"}},
		"cut": {Events: []openaifake.Event{{Text: "half"}, call("9", "list", `{}`)}, Cut: true}, "empty": {Events: []openaifake.Event{{Finish: "stop"}}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, false, openaifake.Script{"big": {calls(call("1", "list", `{}`)), bad, answer("ok")}})
			s := fx.session(fx.config())
			fx.turn(context.Background(), s, "first", Failed)
			fx.turn(context.Background(), s, "try again", Completed)
			if got := roles(fx.sendable()); got != "system user user assistant tool user" {
				t.Fatal(got)
			}
		})
	}
}

func TestCutAnswerIsKeptWithoutItsCalls(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {
		{Events: []openaifake.Event{{Text: "part one"}, call("1", "list", `{}`), {Finish: "length"}}}, answer("part two")}})
	s := fx.session(fx.config())
	fx.turn(context.Background(), s, "write", OutputLimit)
	fx.turn(context.Background(), s, "go on", Completed)
	if msgs := fx.sendable(); roles(msgs) != "system user user assistant user" || msgs[3].Content != "part one" {
		t.Fatalf("%+v", msgs)
	}
}

func TestFullConversationTakesNoMoreTurns(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {answer("never")}})
	cfg := fx.config()
	cfg.MaxTokens = 100 << 20
	s := fx.session(cfg)
	s.a.add(modelrelay.Message{Role: "user", Content: strings.Repeat("x", maxTranscript)})
	size := s.a.size
	for range 3 {
		if res := fx.turn(context.Background(), s, "more", Failed); res.Failure != modelrelay.ContextOverflow {
			t.Fatalf("%+v", res)
		}
	}
	if s.a.size != size || len(fx.model.Requests()) != 0 {
		t.Fatalf("the refused turns grew the history by %d bytes and sent %d requests", s.a.size-size, len(fx.model.Requests()))
	}
}

func TestTurnRefusesBadMessages(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {answer("never")}})
	s := fx.session(fx.config())
	for _, text := range []string{" \n", strings.Repeat("x", maxTask+1)} {
		if _, err := s.Turn(context.Background(), text); err == nil || len(fx.events) != 0 {
			t.Fatalf("%.10q: %v, %d events", text, err, len(fx.events))
		}
	}
}

// A cancel can hit while the MCP session is being opened again.
func TestCancelledReopenIsRepeated(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {answer("x")}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := fx.server.open(ctx); err == nil {
		t.Fatal("opened with a cancelled context")
	}
	if out, isErr, err := fx.server.Call(context.Background(), "search", []byte(`{"q":"x"}`)); err != nil || isErr || !strings.Contains(out, "served") {
		t.Fatalf("%q %v %v", out, isErr, err)
	}
}
