package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/agentloop"
	"xmustard/api-go/internal/openaifake"
)

func say(s string) openaifake.Turn {
	return openaifake.Turn{Events: []openaifake.Event{{Text: s}, {Finish: "stop"}, {Usage: &openaifake.Usage{Prompt: 70, Cached: 60, Completion: 5}}}}
}

// talk runs interactive mode on scripted input, as through a pipe.
func talk(t *testing.T, input string, turns []openaifake.Turn, con console, extra ...string) (int, string, string, *openaifake.Server) {
	t.Helper()
	fake, err := openaifake.Start(openaifake.Script{openaifake.AnyModel: turns})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	env := map[string]string{"XMUSTARD_MODEL_API_KEY": testKey, "XMUSTARD_MODEL_BASE_URL": fake.BaseURL(),
		"XMUSTARD_ORCHESTRATOR_MODEL": "big", "XMUSTARD_SISTER_MODEL": "small", "XMUSTARD_API_BASE": stubAPI(t), "XMUSTARD_WORKSPACE_ID": "ws"}
	if con.in == nil {
		con.in = strings.NewReader(input)
	}
	if con.signals == nil {
		con.signals = func() <-chan os.Signal { return nil }
	}
	var out, errOut bytes.Buffer
	code := run(context.Background(), append([]string{"-workspace", t.TempDir()}, extra...), func(k string) string { return env[k] }, con, &out, &errOut)
	if s := out.String() + errOut.String(); strings.Contains(s, testKey) {
		t.Fatalf("the key was printed:\n%s", s)
	}
	return code, out.String(), errOut.String(), fake
}

func users(r openaifake.Request) []string {
	var out []string
	for _, m := range r.Messages() {
		if m.Role == "user" {
			out = append(out, m.Content)
		}
	}
	return out
}

func TestInteractiveTurns(t *testing.T) {
	turns := append(twoTurns(), say("Two."))
	code, out, errOut, fake := talk(t, "one\n\n  \ntwo", turns, console{}) // no line end after the last prompt
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	for _, want := range []string{"> ground {} (ok, ", "Looking.[31m\n> list {} (ok, ", "All good.\n[2 requests, ~", "Two.\n[1 request, 70 input (60 cached), 5 output tokens, "} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") || strings.Contains(out, "outcome") || strings.Count(out, "> ground") != 1 {
		t.Errorf("output:\n%s", out)
	}
	reqs := fake.Requests()
	if got := users(reqs[2]); len(got) != 3 || got[1] != "one" || got[2] != "two" {
		t.Fatalf("%q", got)
	}
}

func TestClearStartsOver(t *testing.T) {
	code, out, _, fake := talk(t, "one\n/clear\n/usage\ntwo\n/quit\nnever\n", []openaifake.Turn{say("1"), say("2")}, console{})
	reqs := fake.Requests()
	if code != 0 || len(reqs) != 2 || strings.Count(out, "> ground") != 2 || !strings.Contains(out, "no model requests") {
		t.Fatalf("exit %d, %d requests\n%s", code, len(reqs), out)
	}
	if got := users(reqs[1]); len(got) != 2 || got[1] != "two" {
		t.Fatalf("%q", got)
	}
}

func TestSlashCommands(t *testing.T) {
	code, out, errOut, fake := talk(t, "/help\n/model\n/tools\n/nope now\n/clear x\n/a \\\nb\nhi\n/usage\n", []openaifake.Turn{say("x")}, console{})
	if code != 0 || len(fake.Requests()) != 1 {
		t.Fatalf("exit %d, %d requests", code, len(fake.Requests()))
	}
	for _, want := range []string{"/clear ", "orchestrator big, sister small", "ground  d\n", "task  ", "first event"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Count(errOut, "unknown command") != 3 {
		t.Errorf("stderr %q", errOut)
	}
}

func TestContinuationAndBounds(t *testing.T) {
	long := strings.Repeat("x", maxInput)
	input := "a\\\r\nb\\\nc\r\n" + // one prompt
		" /etc is odd\n" + // a space lets a prompt start with a slash
		long + "y\\\nits second line\n" + // too long, with the line that belongs to it
		long[:maxInput-1] + "\\\nzz\n" + // too long together
		long + "\n" +
		"end\\" // the input ends in a continued prompt
	code, _, errOut, fake := talk(t, input, []openaifake.Turn{say("1"), say("2"), say("3"), say("4")}, console{})
	if code != 0 || strings.Count(errOut, "exceeds 65536 bytes") != 2 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	reqs := fake.Requests()
	if got := users(reqs[len(reqs)-1])[1:]; len(got) != 4 || got[0] != "a\nb\nc" || got[1] != " /etc is odd" || got[2] != long || got[3] != "end" {
		t.Fatalf("%d prompts, the first %.40q", len(got), got)
	}
}

func TestInteractiveJSON(t *testing.T) {
	code, out, errOut, _ := talk(t, "one\n/model\ntwo\n", []openaifake.Turn{say("1"), {Status: 401}}, console{}, "--json")
	var types []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var e agentloop.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("%v in %q", err, line)
		}
		types = append(types, e.Type)
	}
	want := "turn_start tool_call tool_result model_request text_delta usage outcome turn_end turn_start model_request usage outcome turn_end"
	// a failed turn does not change the exit status: the session went on
	if got := strings.Join(types, " "); code != 0 || got != want || !strings.Contains(errOut, "orchestrator big") {
		t.Fatalf("exit %d, stderr %q, events\n%s", code, errOut, got)
	}
}

func TestTerminalLook(t *testing.T) {
	turns := []openaifake.Turn{
		{Events: []openaifake.Event{{ToolCall: &openaifake.ToolCall{ID: "1", Name: "task", Arguments: `{"role":"locate","brief":"Find the file that holds the total and report it."}`}}, {Finish: "tool_calls"}}},
		{Events: []openaifake.Event{{ToolCall: &openaifake.ToolCall{ID: "1", Name: "list", Arguments: "{}"}}, {Finish: "tool_calls"}}},
		say("helper report"), say("Done."), {Status: 401}}
	code, out, _, _ := talk(t, "a\\\nb\nc\n", turns, console{terminal: true, color: true})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"> | \x1b[2m> ground {}\x1b[0m\x1b[2m (ok, ", "\n\x1b[2m    locate > list {}\x1b[0m\x1b[2m (ok, ",
		"\n\x1b[2m> task done (ok, ", "\nDone.\n\x1b[2m[4 requests, ", "> turn ended: failed: model call failed (auth, HTTP 401)", "\n> \n"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%q", want, out)
		}
	}
	if strings.Contains(out, "helper report") {
		t.Error("the helper's text was shown")
	}
}

// gate gives its first text at once and the rest only when released.
type gate struct {
	first io.Reader
	open  chan struct{}
	rest  io.Reader
}

func (g *gate) Read(p []byte) (int, error) {
	if n, err := g.first.Read(p); err == nil {
		return n, nil
	}
	<-g.open
	return g.rest.Read(p)
}

func TestInterrupts(t *testing.T) {
	held := openaifake.Turn{Events: []openaifake.Event{{Text: "thinking"}}, Hold: true}
	start := func(t *testing.T, input string, sig os.Signal, wait time.Duration, turns ...openaifake.Turn) (int, string, *openaifake.Server) {
		ch := make(chan os.Signal, 4)
		g := &gate{first: strings.NewReader(input), open: make(chan struct{}), rest: strings.NewReader("next\n")}
		time.AfterFunc(wait, func() { ch <- sig })
		time.AfterFunc(wait+500*time.Millisecond, func() { close(g.open) })
		code, out, _, fake := talk(t, "", turns, console{in: g, signals: func() <-chan os.Signal { return ch }})
		return code, out, fake
	}
	t.Run("in a turn", func(t *testing.T) {
		code, out, fake := start(t, "first\n", os.Interrupt, 500*time.Millisecond, held, say("ok"))
		reqs := fake.Requests()
		if code != 0 || len(reqs) != 2 || !strings.Contains(out, "turn ended: cancelled") {
			t.Fatalf("exit %d, %d requests\n%s", code, len(reqs), out)
		}
		if got := users(reqs[1]); got[1] != "first" || got[len(got)-1] != "next" {
			t.Fatalf("%q", got)
		}
	})
	t.Run("at the prompt", func(t *testing.T) {
		if code, _, fake := start(t, "", os.Interrupt, 200*time.Millisecond, say("never")); code != exitCancelled || len(fake.Requests()) != 0 {
			t.Fatalf("exit %d", code)
		}
	})
	t.Run("in a continued prompt", func(t *testing.T) {
		code, _, fake := start(t, "dropped\\\n", os.Interrupt, 200*time.Millisecond, say("ok"))
		if code != 0 || len(users(fake.Requests()[0])) != 2 || users(fake.Requests()[0])[1] != "next" {
			t.Fatalf("exit %d", code)
		}
	})
	t.Run("another signal ends the session after the turn", func(t *testing.T) {
		code, out, fake := start(t, "first\n", os.Kill, 500*time.Millisecond, held, say("never"))
		if code != exitCancelled || len(fake.Requests()) != 1 || !strings.Contains(out, "turn ended: cancelled") {
			t.Fatalf("exit %d\n%s", code, out)
		}
	})
}

type closedPipe struct{}

func (closedPipe) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestInteractiveEndsWithoutAReader(t *testing.T) {
	fake, err := openaifake.Start(openaifake.Script{openaifake.AnyModel: {say("1"), say("2")}})
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	env := map[string]string{"XMUSTARD_MODEL_BASE_URL": fake.BaseURL(), "XMUSTARD_ORCHESTRATOR_MODEL": "m", "XMUSTARD_API_BASE": stubAPI(t), "XMUSTARD_WORKSPACE_ID": "ws"}
	code := run(context.Background(), []string{"-workspace", t.TempDir()}, func(k string) string { return env[k] },
		console{in: strings.NewReader("a\nb\n"), signals: func() <-chan os.Signal { return nil }}, closedPipe{}, io.Discard)
	if code != exitFailed || len(fake.Requests()) != 0 {
		t.Fatalf("exit %d, %d requests", code, len(fake.Requests()))
	}
}
