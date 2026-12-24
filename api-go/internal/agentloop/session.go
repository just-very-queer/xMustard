package agentloop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"xmustard/api-go/internal/modelrelay"
	"xmustard/api-go/internal/redact"
)

// What a cancelled turn leaves in the history, for the model's next request. Endpoints
// reject an assistant message whose tool calls lack results, so every call gets one.
const (
	callNotRun      = "not run: the user cancelled the turn before this call"
	callInterrupted = "\n[the user cancelled the turn while this call ran; it may have had effects]"
	turnCancelled   = "[The user cancelled the turn above. Tool results before this line stand; nothing else was finished. Do not resume that work unless the next message asks for it.]"
)

// Session is one conversation over several user turns. The system prompt, the tool table
// and the first turn's ground and recall never change in it, so an endpoint's prompt
// cache keeps hitting (harness design 5.2). MaxSteps bounds a turn, MaxTokens the session.
// A Session is not safe for concurrent use.
type Session struct {
	a      *agent
	primed bool // ground and recall are in the history
	turns  int
}

// NewSession opens a session; nothing is fetched or sent before the first turn.
func NewSession(cfg Config) (*Session, error) {
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = DefaultMaxSteps
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = DefaultMaxTokens
	}
	if cfg.wait == nil {
		cfg.wait = wait
	}
	ws, err := openWorkspace(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("the workspace cannot be opened: %w", err)
	}
	r := &run{cfg: cfg, ws: ws, red: redact.New(redact.WithEnv(cfg.Secrets...)), start: time.Now()}
	return &Session{a: r.newAgent(roleOrchestrator, cfg.Orchestrator, orchestratorPrompt)}, nil
}

// Close releases the workspace. The session cannot be used afterwards.
func (s *Session) Close() { s.a.ws.Close() }

// Usage lists the session's model requests so far, helpers included.
func (s *Session) Usage() []UsageRow { return slices.Clone(s.a.usage) }

// Tools is what the orchestrator is offered.
func (s *Session) Tools() []modelrelay.Tool { return slices.Clone(s.a.tools) }

// Turn sends one user message and works until the model answers, a cap is reached, a call
// fails or ctx ends. It emits turn_start and turn_end around the run's events. After a
// cancelled or failed turn the session takes further turns; once its token cap or the
// conversation limit is reached every turn ends the same way. The error is for a message
// that was not accepted.
func (s *Session) Turn(ctx context.Context, message string) (Result, error) {
	if err := checkTask(message); err != nil {
		return Result{}, err
	}
	s.turns++
	began := time.Now()
	_ = s.a.emit(Event{Type: EventTurnStart, Role: string(roleOrchestrator), Turn: s.turns})
	res := s.turn(ctx, message)
	_ = s.a.emit(Event{Type: EventTurnEnd, Role: string(roleOrchestrator), Turn: s.turns, Outcome: res.Outcome, MS: time.Since(began).Milliseconds()})
	return res, nil
}

func checkTask(task string) error {
	if strings.TrimSpace(task) == "" {
		return errors.New("the task is empty")
	}
	if len(task) > maxTask {
		return fmt.Errorf("the task exceeds %d bytes", maxTask)
	}
	return nil
}

func (s *Session) turn(ctx context.Context, message string) Result {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a := s.a
	a.turnBase, a.changed = a.steps, nil
	before := len(a.usage)
	var res Result
	if a.size > maxTranscript {
		res = a.overflow() // refused before it is added, or refused messages would pile up
	} else {
		if !s.primed {
			// A fetch cut short by a cancel is thrown away: no model saw it, so the next
			// turn can still put a complete one at the same place.
			if first := a.firstTurn(ctx, message); ctx.Err() == nil {
				m := modelrelay.Message{Role: "user", Content: first}
				a.history = slices.Insert(a.history, 1, m)
				a.size += m.Size()
				s.primed = true
			}
		}
		a.add(modelrelay.Message{Role: "user", Content: a.clean(message)})
		res = a.loop(ctx)
		if res.Outcome == Cancelled {
			a.add(modelrelay.Message{Role: "user", Content: turnCancelled})
		}
	}
	if a.emitErr != nil {
		res = Result{Outcome: Failed, Detail: "the event reader is gone: " + a.emitErr.Error(), Changed: res.Changed}
	}
	res.Usage = slices.Clone(a.usage[before:])
	_ = a.emit(Event{Type: EventOutcome, Role: string(roleOrchestrator), Outcome: res.Outcome, Failure: res.Failure, Detail: res.Detail})
	return res
}
