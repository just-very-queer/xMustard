// Package agentloop is xMustard's own agent loop: a model called over modelrelay, the
// nine xMustard tools through the running API, and a few local tools confined to the
// workspace. One process, no runtime to install, every buffer bounded.
package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"xmustard/api-go/internal/modelrelay"
	"xmustard/api-go/internal/redact"
)

const (
	// DefaultMaxSteps bounds a turn and DefaultMaxTokens a session, helpers included.
	DefaultMaxSteps  = 60
	DefaultMaxTokens = 1_000_000

	maxTranscript   = 1536 << 10 // bytes of messages in one conversation; there is no compaction
	maxFirstTurn    = 16 << 10   // ground and recall together
	maxTask         = 64 << 10
	maxEventPreview = 2 << 10
)

// Model is the part of modelrelay.Client the loop needs.
type Model interface {
	Stream(ctx context.Context, req modelrelay.Request, onText func(string) error) (*modelrelay.Response, error)
	EstimateInput(req modelrelay.Request) int
}

// ToolServer is the part of XMustard the loop needs.
type ToolServer interface {
	Tools() []modelrelay.Tool
	Call(ctx context.Context, name string, args json.RawMessage) (text string, isError bool, err error)
}

// Config configures a run.
type Config struct {
	Model        Model
	Orchestrator string // model name
	Sister       string // model name for delegated work; empty offers no task tool
	Server       ToolServer
	Root         string // workspace directory
	ReadOnly     bool   // no edit and no bash
	MaxSteps     int    // model requests per turn, helpers included; 0 takes the default
	MaxTokens    int    // input plus output tokens per session, helpers included; 0 takes the default
	// Secrets are literal values kept out of every message and event.
	Secrets []redact.EnvSecret
	// Emit receives the run's events in order; an error from it ends the run.
	Emit func(Event) error

	wait func(context.Context, time.Duration) // between retries; tests replace it
}

// Event types.
const (
	EventModelRequest = "model_request"
	EventTextDelta    = "text_delta"
	EventToolCall     = "tool_call"
	EventToolResult   = "tool_result"
	EventUsage        = "usage"
	EventRetry        = "retry" // a failed model call is sent again after MS
	EventOutcome      = "outcome"
	EventTurnStart    = "turn_start" // Session.Turn only
	EventTurnEnd      = "turn_end"
)

// Event is one step of a run, one JSON line in --json mode.
type Event struct {
	Type  string `json:"type"`
	TMS   int64  `json:"t_ms"` // since the session started
	Role  string `json:"role"`
	Turn  int    `json:"turn,omitempty"` // turn_start and turn_end: turn number in the session
	Step  int    `json:"step,omitempty"` // model request number in the session
	Model string `json:"model,omitempty"`

	Text string `json:"text,omitempty"` // text_delta; a bounded preview in tool_result

	Tool      string `json:"tool,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Args      string `json:"args,omitempty"` // bounded
	OK        *bool  `json:"ok,omitempty"`   // tool_result
	Bytes     int    `json:"bytes,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	MS        int64  `json:"ms,omitempty"`

	Usage *UsageRow `json:"usage,omitempty"`

	Outcome Outcome          `json:"outcome,omitempty"`
	Failure modelrelay.Class `json:"failure,omitempty"`
	Detail  string           `json:"detail,omitempty"`
}

// UsageRow accounts for one model request.
type UsageRow struct {
	Role  string `json:"role"`
	Model string `json:"model"`
	modelrelay.Usage
	FirstEventMS int64            `json:"first_event_ms"` // 0: no event came
	TotalMS      int64            `json:"total_ms"`
	Failure      modelrelay.Class `json:"failure,omitempty"`
}

// Outcome is how a run ended.
type Outcome string

const (
	Completed   Outcome = "completed"
	Failed      Outcome = "failed"
	Cancelled   Outcome = "cancelled"
	StepCap     Outcome = "step_cap"
	TokenCap    Outcome = "token_cap"
	OutputLimit Outcome = "output_limit" // the endpoint's output limit cut the answer
)

// Result is a finished turn.
type Result struct {
	Outcome Outcome
	Failure modelrelay.Class // set when a model call failed
	Detail  string
	Text    string // the final answer, or what there was of it
	Changed []string
	Usage   []UsageRow
}

// run is the state a session shares with its helpers.
type run struct {
	cfg   Config
	ws    *workspace
	red   *redact.Redactor
	start time.Time
	steps int
	// turnBase is the value of steps when the turn began.
	turnBase int
	tokens   int
	usage    []UsageRow
	emitErr  error
}

// Run works on one task: a session of one turn, without turn markers. The error is for a
// run that could not start; every started run has an outcome.
func Run(ctx context.Context, cfg Config, task string) (Result, error) {
	if err := checkTask(task); err != nil {
		return Result{}, err
	}
	s, err := NewSession(cfg)
	if err != nil {
		return Result{}, err
	}
	defer s.Close()
	return s.turn(ctx, task), nil
}

// clean removes credentials from text before it reaches a model or an event.
func (r *run) clean(s string) string {
	s, _ = r.red.String(s)
	return s
}

func (r *run) emit(e Event) error {
	if r.emitErr != nil {
		return r.emitErr
	}
	if r.cfg.Emit == nil {
		return nil
	}
	e.TMS = time.Since(r.start).Milliseconds()
	r.emitErr = r.cfg.Emit(e)
	return r.emitErr
}

// agent is one conversation: the orchestrator's or a helper's.
type agent struct {
	*run
	role    role
	model   string
	maxStep int
	system  string
	tools   []modelrelay.Tool
	allowed map[string]bool
	scope   func(rel string) error // limits edit; nil allows the workspace
	history []modelrelay.Message
	size    int
	changed []string
}

func (r *run) newAgent(ro role, model, system string) *agent {
	a := &agent{run: r, role: ro, model: model, maxStep: r.cfg.MaxSteps, allowed: map[string]bool{}}
	offer := func(t modelrelay.Tool) {
		if ro.allows(t.Name) && !(r.cfg.ReadOnly && writesLocally[t.Name]) {
			a.tools, a.allowed[t.Name] = append(a.tools, t), true
		}
	}
	for _, t := range r.cfg.Server.Tools() {
		offer(t)
	}
	for _, t := range localTools {
		offer(t)
	}
	if r.cfg.Sister != "" {
		offer(taskTool)
	}
	a.add(modelrelay.Message{Role: "system", Content: system})
	return a
}

func (a *agent) add(m modelrelay.Message) {
	a.history = append(a.history, m)
	a.size += m.Size()
}

// addAnswer keeps an answer without tool calls for the next turn.
func (a *agent) addAnswer(text string) {
	if strings.TrimSpace(text) != "" {
		a.add(modelrelay.Message{Role: "assistant", Content: text})
	}
}

// firstTurn calls ground and recall once and returns them as one message. A tool that
// fails is named, so the model does not take silence for a clean repository.
func (a *agent) firstTurn(ctx context.Context, task string) string {
	var b strings.Builder
	b.WriteString(contextHeader)
	q, _ := json.Marshal(map[string]string{"q": strings.ToValidUTF8(a.clean(task)[:min(len(a.clean(task)), 400)], "")})
	for i, t := range []struct {
		name string
		args json.RawMessage
	}{{"ground", json.RawMessage(`{}`)}, {"recall", q}} {
		if !a.allowed[t.name] {
			continue
		}
		out, _ := a.dispatch(ctx, modelrelay.ToolCall{ID: "first-turn-" + t.name, Name: t.name, Arguments: string(t.args)})
		// recall gets what ground left of the budget
		out, _ = clip(out, (maxFirstTurn-b.Len())/(2-i)-64)
		fmt.Fprintf(&b, "\n\n<%s>\n%s\n</%s>", t.name, out, t.name)
	}
	return b.String()
}

func (a *agent) overflow() Result {
	return Result{Outcome: Failed, Failure: modelrelay.ContextOverflow, Changed: a.changed,
		Detail: fmt.Sprintf("the conversation exceeds %d bytes and this loop does not compact", maxTranscript)}
}

// loop leaves a history the next request can send, however it ends: every tool call in
// it has a result, and a model call that failed or was cancelled leaves nothing.
func (a *agent) loop(ctx context.Context) Result {
	end := func(o Outcome, detail string) Result {
		return Result{Outcome: o, Detail: detail, Changed: a.changed}
	}
	text := ""
	failures := 0 // model calls failed in a row
	for step := 0; ; step++ {
		if ctx.Err() != nil {
			return end(Cancelled, "the run was cancelled")
		}
		if step >= a.maxStep || a.steps-a.turnBase >= a.cfg.MaxSteps {
			return end(StepCap, fmt.Sprintf("the step cap was reached after %d model requests", a.steps-a.turnBase))
		}
		if a.size > maxTranscript {
			return a.overflow()
		}
		req := modelrelay.Request{Model: a.model, Messages: a.history, Tools: a.tools}
		if est := a.cfg.Model.EstimateInput(req); a.tokens+est > a.cfg.MaxTokens {
			return end(TokenCap, fmt.Sprintf("the next request needs about %d tokens; %d of %d are used", est, a.tokens, a.cfg.MaxTokens))
		}
		a.steps++
		n := a.steps
		if a.emit(Event{Type: EventModelRequest, Role: string(a.role), Step: n, Model: a.model}) != nil {
			return end(Failed, "")
		}
		shown := false
		resp, err := a.cfg.Model.Stream(ctx, req, func(s string) error {
			shown = true
			return a.emit(Event{Type: EventTextDelta, Role: string(a.role), Step: n, Text: s})
		})
		if resp == nil {
			resp = &modelrelay.Response{}
		}
		a.tokens += resp.Usage.Input + resp.Usage.Output
		row := UsageRow{Role: string(a.role), Model: a.model, Usage: resp.Usage,
			FirstEventMS: resp.FirstEvent.Milliseconds(), TotalMS: resp.Total.Milliseconds()}
		var f *modelrelay.Failure
		if errors.As(err, &f) {
			row.Failure = f.Class
		}
		a.usage = append(a.usage, row)
		if a.emit(Event{Type: EventUsage, Role: string(a.role), Step: n, Usage: &row}) != nil {
			return end(Failed, "")
		}
		if resp.Text != "" {
			text = resp.Text
		}
		if err != nil {
			// text already shown would be shown twice
			if f != nil && ctx.Err() == nil && !shown {
				if d, ok := retryDelay(f, failures, time.Now()); ok {
					failures++
					if a.emit(Event{Type: EventRetry, Role: string(a.role), Step: n, Model: a.model, Failure: f.Class,
						MS: d.Milliseconds(), Detail: fmt.Sprintf("retry %d of %d", failures, maxRetries)}) != nil {
						return end(Failed, "")
					}
					a.cfg.wait(ctx, d)
					continue
				}
			}
			res := end(Failed, err.Error())
			if ctx.Err() != nil {
				res = end(Cancelled, "the run was cancelled")
			} else if f != nil {
				res.Failure, res.Detail = f.Class, f.Error()+"; "+f.Class.Hint()
				if failures > 0 {
					res.Detail += fmt.Sprintf(" (retries: %d)", failures)
				}
			}
			res.Text = text
			return res
		}
		failures = 0
		if resp.Finish == modelrelay.FinishLength {
			// calls in a cut answer may be cut too, so none of them runs or is kept
			a.addAnswer(resp.Text)
			res := end(OutputLimit, "the endpoint's output limit cut the answer")
			res.Text = text
			return res
		}
		if len(resp.ToolCalls) == 0 {
			if strings.TrimSpace(resp.Text) == "" || resp.Finish == modelrelay.FinishTools {
				res := end(Failed, "the model ended its turn without an answer or a tool call")
				res.Failure = modelrelay.Protocol
				return res
			}
			a.addAnswer(resp.Text)
			res := end(Completed, "")
			res.Text = resp.Text
			return res
		}
		msg := modelrelay.Message{Role: "assistant", Content: resp.Text, Reasoning: resp.Reasoning, ReasoningField: resp.ReasoningField}
		for _, c := range resp.ToolCalls {
			if !json.Valid([]byte(c.Arguments)) {
				c.Arguments = "{}" // endpoints reject a history whose arguments do not parse
			}
			msg.ToolCalls = append(msg.ToolCalls, c)
		}
		a.add(msg)
		for _, c := range resp.ToolCalls {
			out := callNotRun
			if ctx.Err() == nil {
				var ok bool
				if out, ok = a.dispatch(ctx, c); !ok && ctx.Err() != nil {
					out += callInterrupted
				}
			}
			if a.emitErr != nil {
				return end(Failed, "")
			}
			a.add(modelrelay.Message{Role: "tool", ToolCallID: c.ID, Content: out})
		}
	}
}

// dispatch runs one call and returns its bounded, redacted result. A bad call is an
// answer to the model, not the end of the run.
func (a *agent) dispatch(ctx context.Context, c modelrelay.ToolCall) (string, bool) {
	args, _ := clip(a.clean(c.Arguments), maxEventPreview)
	name, _ := clip(c.Name, 128)
	if a.emit(Event{Type: EventToolCall, Role: string(a.role), Tool: name, CallID: c.ID, Args: args}) != nil {
		return "", false
	}
	began := time.Now()
	out, ok := a.call(ctx, c)
	out, cut := clip(a.clean(out), maxToolResult)
	preview, _ := clip(out, maxEventPreview)
	_ = a.emit(Event{Type: EventToolResult, Role: string(a.role), Tool: name, CallID: c.ID, OK: &ok, Text: preview,
		Bytes: len(out), Truncated: cut, MS: time.Since(began).Milliseconds()})
	return out, ok
}
