package agentloop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xmustard/api-go/internal/openaifake"
)

const goodBrief = "Find where the add function is defined and report its path and line."

func taskCall(role, brief string, scope ...string) openaifake.Event {
	b, _ := json.Marshal(map[string]any{"role": role, "brief": brief, "scope": scope})
	return call("t", "task", string(b))
}

func envelopeOf(t *testing.T, fx *fixture) envelope {
	t.Helper()
	var e envelope
	if err := json.Unmarshal([]byte(fx.lastTool()), &e); err != nil {
		t.Fatalf("%v in %q", err, fx.lastTool())
	}
	return e
}

func (fx *fixture) requestsTo(model string) (out []openaifake.Request) {
	for _, r := range fx.model.Requests() {
		if r.Model == model {
			out = append(out, r)
		}
	}
	return out
}

func TestDelegation(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{
		"big": {calls(taskCall("locate", goodBrief)), answer("Done.")},
		"small": {
			calls(call("1", "search", `{"q":"add"}`), call("2", "bash", `{"command":"touch x"}`), call("3", "edit", `{"path":"x","old_string":"","new_string":"y"}`), taskCall("locate", goodBrief)),
			answer("add is at calc.py:1"),
		}})
	cfg := fx.config()
	cfg.Sister = "small"
	res := fx.run(context.Background(), cfg)
	if res.Outcome != Completed {
		t.Fatalf("%+v", res)
	}
	helper := fx.requestsTo("small")
	if got := strings.Join(helper[0].ToolNames(), " "); got != "ground search explain impact read list" {
		t.Errorf("the locate helper is offered %q", got)
	}
	msgs := helper[0].Messages()
	if len(msgs) != 2 || msgs[0].Content != helperPrompt || msgs[1].Content != goodBrief {
		t.Errorf("the helper starts with %+v", msgs)
	}
	for _, m := range helper[1].Messages()[4:] {
		if !strings.Contains(m.Content, "there is no tool") {
			t.Errorf("a tool outside the role ran: %q", m.Content)
		}
	}
	if _, err := os.Stat(filepath.Join(fx.dir, "x")); err == nil {
		t.Error("the read-only helper wrote a file")
	}
	e := envelopeOf(t, fx)
	if e.Status != Completed || e.Summary != "add is at calc.py:1" || len(e.Changed) != 0 || e.Usage.Requests != 2 || e.Usage.Input != 200 {
		t.Errorf("envelope %+v", e)
	}
	if len(res.Usage) != 4 || res.Usage[1].Role != "locate" || res.Usage[1].Model != "small" {
		t.Errorf("usage %+v", res.Usage)
	}
}

func TestEditHelperStaysInScope(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{
		"big": {calls(taskCall("edit", "Change the word one to two in the file sub/a.txt and report it.", "sub")), answer("Done.")},
		"small": {
			calls(call("1", "edit", `{"path":"sub/a.txt","old_string":"one","new_string":"two"}`), call("2", "edit", `{"path":"b.txt","old_string":"one","new_string":"two"}`)),
			answer("Changed."),
		}})
	fx.write("sub/a.txt", "one")
	fx.write("b.txt", "one")
	cfg := fx.config()
	cfg.Sister = "small"
	res := fx.run(context.Background(), cfg)
	a, _ := os.ReadFile(filepath.Join(fx.dir, "sub/a.txt"))
	b, _ := os.ReadFile(filepath.Join(fx.dir, "b.txt"))
	if string(a) != "two" || string(b) != "one" {
		t.Fatalf("a=%q b=%q", a, b)
	}
	if e := envelopeOf(t, fx); strings.Join(e.Changed, ",") != "sub/a.txt" || strings.Join(res.Changed, ",") != "sub/a.txt" {
		t.Fatalf("%+v %v", e, res.Changed)
	}
}

func TestBriefsAreChecked(t *testing.T) {
	word := strings.Repeat("word ", 400)
	for name, tc := range map[string]struct {
		in taskArgs
		ok bool
	}{
		"prose":       {taskArgs{Role: "locate", Brief: goodBrief}, true},
		"with paths":  {taskArgs{Role: "review", Brief: "Review api-go/internal/agentloop/loop.go, lines 10 to 40. Check that `run()` cannot return twice, and report path:line."}, true},
		"not English": {taskArgs{Role: "locate", Brief: "यह फ़ंक्शन कहाँ परिभाषित है, फ़ाइल और पंक्ति बताइए।"}, true},
		"400 words":   {taskArgs{Role: "locate", Brief: word}, true},
		"401 words":   {taskArgs{Role: "locate", Brief: word + "more"}, false},
		"no role":     {taskArgs{Brief: goodBrief}, false},
		"other role":  {taskArgs{Role: "orchestrator", Brief: goodBrief}, false},
		"too short":   {taskArgs{Role: "locate", Brief: "find add"}, false},
		"JSON":        {taskArgs{Role: "locate", Brief: `{"goal": "find", "the": "add", "function": "now", "please": "ok"}`}, false},
		"code":        {taskArgs{Role: "review", Brief: "x := f(a[i], b); if x != nil && y { return (x + 1) * 2 } // ???"}, false},
		"code block":  {taskArgs{Role: "review", Brief: goodBrief + "\n```\ncode\n```"}, false},
	} {
		if err := checkBrief(tc.in); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRefusedDelegationStartsNoHelper(t *testing.T) {
	for name, c := range map[string]openaifake.Event{
		"edit without scope":   taskCall("edit", goodBrief),
		"scope outside":        taskCall("edit", goodBrief, "../other"),
		"unknown role":         taskCall("deploy", goodBrief),
		"edit while read-only": taskCall("edit", goodBrief, "sub"),
	} {
		ro := name == "edit while read-only"
		fx := newFixture(t, ro, openaifake.Script{"big": {calls(c), answer("ok")}, "small": {answer("never")}})
		cfg := fx.config()
		cfg.Sister, cfg.ReadOnly = "small", ro
		fx.run(context.Background(), cfg)
		if n := len(fx.requestsTo("small")); n != 0 || !strings.Contains(fx.lastTool(), "refused") {
			t.Errorf("%s: %d helper requests, %q", name, n, fx.lastTool())
		}
	}
}

func TestHelperFailureReachesTheOrchestrator(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{
		"big":   {calls(taskCall("locate", goodBrief)), answer("I did it myself.")},
		"small": {{Events: []openaifake.Event{{Text: "partial"}}, Cut: true}}})
	cfg := fx.config()
	cfg.Sister = "small"
	if res := fx.run(context.Background(), cfg); res.Outcome != Completed {
		t.Fatalf("%+v", res)
	}
	if e := envelopeOf(t, fx); e.Status != Failed || !strings.Contains(e.Summary, "partial") || !strings.Contains(e.Summary, "network") {
		t.Fatalf("%+v", e)
	}
}

func TestHelpersDrawOnTheRunsCaps(t *testing.T) {
	list := calls(call("1", "list", `{}`))
	fx := newFixture(t, false, openaifake.Script{
		"big":   {calls(taskCall("locate", goodBrief)), answer("over the cap")},
		"small": {list, list, list, list}})
	cfg := fx.config()
	cfg.Sister, cfg.MaxSteps = "small", 3
	if res := fx.run(context.Background(), cfg); res.Outcome != StepCap || len(fx.model.Requests()) != 3 {
		t.Fatalf("%+v after %d requests", res, len(fx.model.Requests()))
	}
}
