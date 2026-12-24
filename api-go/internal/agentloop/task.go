package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"xmustard/api-go/internal/modelrelay"
)

// Delegation (harness design 4.1 and 4.2): the task tool runs a helper conversation on
// the sister model in this process, over one more HTTP stream. The helper starts with
// the brief alone, draws on the run's caps, and answers with an envelope.

const (
	maxBriefWords   = 400
	minBriefWords   = 5
	maxHelperSteps  = 20
	maxSummaryBytes = 4 << 10
	maxScopePaths   = 20
)

const (
	roleEdit   role = "edit"
	roleLocate role = "locate"
	roleReview role = "review"
)

// roleTools is what a helper may use. No helper gets bash, remember, verify or task:
// commands and memory stay with the orchestrator, and delegation does not nest.
var roleTools = map[role]map[string]bool{
	roleEdit:   set("ground", "search", "explain", "impact", "read", "list", "edit"),
	roleLocate: set("ground", "search", "explain", "impact", "read", "list"),
	roleReview: set("ground", "recall", "search", "explain", "impact", "diagnostics", "read", "list"),
}

func (r role) allows(tool string) bool { return r == roleOrchestrator || roleTools[r][tool] }

var taskTool = modelrelay.Tool{Name: "task",
	Description: "Delegate one self-contained piece of work to a helper model with its own context. role: locate (find code, read-only), review (judge code, read-only) or edit (a contained change inside scope). brief: plain prose, at most 400 words, naming the files, the goal and what to report; no code blocks. Returns status, summary, changed_paths and usage.",
	Parameters:  schema(`{"type":"object","properties":{"role":{"type":"string","enum":["edit","locate","review"]},"brief":{"type":"string"},"scope":{"type":"array","items":{"type":"string"},"description":"files or directories the helper may change; required for edit"}},"required":["role","brief"],"additionalProperties":false}`)}

type taskArgs struct {
	Role  role     `json:"role"`
	Brief string   `json:"brief"`
	Scope []string `json:"scope"`
}

// envelope is all the orchestrator sees of a helper's work.
type envelope struct {
	Status  Outcome  `json:"status"`
	Summary string   `json:"summary"`
	Changed []string `json:"changed_paths"`
	Usage   struct {
		Requests int `json:"requests"`
		modelrelay.Usage
	} `json:"usage"`
}

func (a *agent) delegate(ctx context.Context, raw []byte) (string, bool) {
	var in taskArgs
	if err := json.Unmarshal(raw, &in); err != nil {
		return "task: the arguments do not fit the tool: " + err.Error(), false
	}
	if err := checkBrief(in); err != nil {
		return "task: refused: " + err.Error(), false
	}
	if in.Role == roleEdit && a.cfg.ReadOnly {
		return "task: refused: this run is read-only", false
	}
	h := a.newAgent(in.Role, a.cfg.Sister, helperPrompt)
	h.maxStep = maxHelperSteps
	if in.Role == roleEdit {
		scope, err := a.editScope(in.Scope)
		if err != nil {
			return "task: refused: " + err.Error(), false
		}
		h.scope = scope
	}
	brief := in.Brief
	if len(in.Scope) > 0 {
		brief += "\n\nScope: " + strings.Join(in.Scope, ", ")
	}
	h.add(modelrelay.Message{Role: "user", Content: a.clean(brief)})
	before := len(a.usage)
	res := h.loop(ctx)
	a.noteChanged(res.Changed...)

	env := envelope{Status: res.Outcome, Changed: res.Changed}
	if env.Changed == nil {
		env.Changed = []string{}
	}
	env.Summary, _ = clip(res.Text, maxSummaryBytes)
	if res.Detail != "" {
		detail, _ := clip(res.Detail, 1024)
		env.Summary = strings.TrimSpace(env.Summary + "\n[" + detail + "]")
	}
	for _, u := range a.usage[before:] { // helpers do not nest or overlap, so these are its own
		env.Usage.Requests++
		env.Usage.Input += u.Input
		env.Usage.CachedInput += u.CachedInput
		env.Usage.Output += u.Output
		env.Usage.Estimated = env.Usage.Estimated || u.Estimated
	}
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false) // a summary quotes code; \u003c for every '<' only costs tokens
	if err := enc.Encode(env); err != nil {
		return "task: the result cannot be encoded", false
	}
	return strings.TrimSpace(out.String()), res.Outcome == Completed
}

// checkBrief refuses what a helper cannot work from: no role, no prose, or a paste.
func checkBrief(in taskArgs) error {
	if roleTools[in.Role] == nil {
		return errors.New("role must be edit, locate or review")
	}
	words := len(strings.Fields(in.Brief))
	switch {
	case words > maxBriefWords:
		return fmt.Errorf("the brief has %d words; at most %d are allowed", words, maxBriefWords)
	case words < minBriefWords || len(in.Brief) > maxBriefWords*40:
		return errors.New("the brief must be a few sentences of prose naming the goal and what to report")
	case strings.Contains(in.Brief, "```"):
		return errors.New("the brief must be prose; name files instead of pasting them")
	}
	letters, others := 0, 0
	for _, r := range in.Brief {
		switch {
		case unicode.IsLetter(r) || unicode.IsMark(r):
			letters++
		case !unicode.IsSpace(r):
			others++
		}
	}
	// prose with paths and names is still mostly letters; JSON, code and tables are not
	if strings.HasPrefix(strings.TrimSpace(in.Brief), "{") || letters < 3*others {
		return errors.New("the brief must be prose, not code or data")
	}
	if len(in.Scope) > maxScopePaths {
		return fmt.Errorf("scope names more than %d paths", maxScopePaths)
	}
	return nil
}

// editScope resolves the scope paths and returns the check the edit tool applies.
func (a *agent) editScope(paths []string) (func(string) error, error) {
	var roots []string
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		rel, err := a.ws.resolve(p, true)
		if err != nil {
			return nil, err
		}
		roots = append(roots, rel)
	}
	if len(roots) == 0 {
		return nil, errors.New("an edit needs scope: the files or directories it may change")
	}
	return func(rel string) error {
		for _, root := range roots {
			if in, err := filepath.Rel(root, rel); err == nil && filepath.IsLocal(in) {
				return nil
			}
		}
		return fmt.Errorf("%s is outside this task's scope (%s)", rel, strings.Join(roots, ", "))
	}, nil
}
