package workspaceops

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Provider-backed run execution makes the OpenAI-compatible provider layer a
// first-class run-execution runtime: instead of shelling out to the codex/opencode
// CLIs, a run executes by calling a model directly (via OpenAIChat) and records the
// same runRecord the CLI path produces — so it shows up in run history, can be
// explained by ExplainRunFailure, etc.
//
// A run uses this path when its runtime is "provider:<name>" (an explicit provider)
// or "route" (task-typed routing picks the provider+model). Everything else falls
// through to the existing CLI runtimes.

// isProviderRuntime reports whether a runtime string selects the provider path and
// returns the provider name ("" means route by task type).
func isProviderRuntime(runtime string) (provider string, ok bool) {
	runtime = strings.TrimSpace(runtime)
	if runtime == "route" {
		return "", true
	}
	if name, found := strings.CutPrefix(runtime, "provider:"); found {
		return strings.TrimSpace(name), true
	}
	return "", false
}

// StartProviderRun executes a prompt against an OpenAI-compatible provider and
// records a completed runRecord. The verified shared context is injected into the
// prompt, just like the CLI run paths; with no caller identity it reads as open mode,
// which carries workspace-visible memory only (see StartProviderRunForCaller).
func StartProviderRun(dataDir, workspaceID, providerName, model, prompt string) (*runRecord, error) {
	return StartProviderRunForCaller(dataDir, workspaceID, providerName, model, prompt, "")
}

// StartProviderRunForCaller is StartProviderRun for a run started by caller, which
// scopes the shared context prepended to the prompt so the run carries only memory
// that principal could recall (WS-29b's reader rule).
func StartProviderRunForCaller(dataDir, workspaceID, providerName, model, prompt, caller string) (*runRecord, error) {
	if _, err := loadSnapshot(dataDir, workspaceID); err != nil {
		return nil, err
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return nil, Invalid("prompt is required")
	}
	grounded := applyActiveContextToPrompt(dataDir, workspaceID, prompt, caller)

	// Resolve provider + model: explicit name, or task-typed routing.
	chosenProvider, chosenModel := providerName, model
	var routeReason string
	if chosenProvider == "" {
		route, err := RouteModel(dataDir, RouteRequest{Prompt: prompt})
		if err != nil {
			return nil, err
		}
		if route.Provider == "" {
			return nil, fmt.Errorf("no provider available to route this run")
		}
		chosenProvider, chosenModel, routeReason = route.Provider, route.Model, route.Reason
	}

	runID := "run_" + hashID(workspaceID, "provider", nowUTC())[:12]
	runtimeLabel := "provider:" + chosenProvider
	run := newProviderRunRecord(dataDir, workspaceID, "provider-run", runID, runtimeLabel, chosenModel, grounded, routeReason)
	if err := saveRunRecord(dataDir, run); err != nil {
		return nil, err
	}

	// Execute the model call and capture its output as the run output.
	executeProviderRun(dataDir, &run, chosenProvider, chosenModel, grounded)
	return &run, nil
}

// newProviderRunRecord builds the record a provider execution starts from. The status
// is "running" until executeProviderRun finalizes it, so a provider run is visible in
// run history while the model call is in flight.
func newProviderRunRecord(dataDir, workspaceID, issueID, runID, runtimeLabel, model, prompt, routeReason string) runRecord {
	run := runRecord{
		RunID:          runID,
		WorkspaceID:    workspaceID,
		IssueID:        issueID,
		Runtime:        runtimeLabel,
		Model:          model,
		Status:         "running",
		Title:          runtimeLabel + ":" + model,
		Prompt:         prompt,
		Command:        []string{runtimeLabel, model},
		CommandPreview: runtimeLabel + " " + model,
		OutputPath:     filepath.Join(dataDir, "workspaces", workspaceID, "runs", runID+".out.json"),
		CreatedAt:      nowUTC(),
		GuidancePaths:  []string{},
	}
	if routeReason != "" {
		run.Summary = map[string]any{"route_reason": routeReason}
	}
	return run
}

// executeProviderRun performs the model call for an already-persisted provider run,
// records the outcome, and persists the terminal record. A success finishes with the
// canonical runStatusCompleted, the same terminal status the managed CLI run paths
// write, so cancel/retry/review treat it like any other finished run.
//
// The terminal write goes through the serialized run transaction, exactly like the
// managed CLI path's finalize: if a cancel committed while the model call was in
// flight, the record stays cancelled instead of being clobbered to completed.
func executeProviderRun(dataDir string, run *runRecord, chosenProvider, chosenModel, prompt string) {
	chat, chatErr := OpenAIChat(dataDir, chosenProvider, ChatRequest{Model: chosenModel, Prompt: prompt})
	completedAt := nowUTC()
	errorText := ""
	content := ""
	if chatErr != nil {
		errorText = chatErr.Error()
		_ = os.WriteFile(run.OutputPath, []byte(errorText), 0o644)
	} else if c, ok := chat["content"].(string); ok {
		content = c
	}
	if chatErr == nil {
		_ = os.WriteFile(run.OutputPath, []byte(content), 0o644)
	}

	final, finalErr := mutateRun(dataDir, run.WorkspaceID, run.RunID, func(r *runRecord) (bool, error) {
		if isTerminalRunStatus(r.Status) {
			return false, nil
		}
		r.CompletedAt = &completedAt
		if chatErr != nil {
			r.Status = "failed"
			errText := errorText
			r.Error = &errText
			code := 1
			r.ExitCode = &code
			return true, nil
		}
		r.Status = runStatusCompleted
		code := 0
		r.ExitCode = &code
		if r.Summary == nil {
			r.Summary = map[string]any{}
		}
		r.Summary["served_by"] = chat["served_by"]
		r.Summary["vision"] = chat["vision"]
		return true, nil
	})
	if finalErr == nil && final != nil {
		*run = *final
	}

	_ = appendRunActivityWithActor(
		dataDir, run.WorkspaceID, run.IssueID, run.RunID, "run.provider",
		fmt.Sprintf("Provider run on %s (%s) finished: %s", chosenProvider, chosenModel, run.Status),
		activityActor{
			Kind:    "agent",
			Name:    chosenProvider,
			Runtime: ptr(run.Runtime),
			Model:   ptr(chosenModel),
			Key:     "agent:" + run.Runtime + ":" + chosenModel,
			Label:   run.Runtime + ":" + chosenModel,
		},
		map[string]any{"provider": chosenProvider, "model": chosenModel, "status": run.Status},
	)
}

// providerRetryStart is what RetryRun needs, after the origin's lock is released, to
// start a provider retry whose record newProviderRetry already saved.
type providerRetryStart struct {
	origin   runRecord
	provider string
	model    string
}

// newProviderRetry builds and saves the queued record of a fresh provider execution of
// a finished provider run's prompt, with RetryOf naming the origin. RetryRun calls it
// under the origin's lock, so a concurrent retry sees the record; nothing here calls a
// model. It returns the provider and model the retry will use (routed again when the
// origin named no provider).
func newProviderRetry(dataDir, workspaceID string, original *runRecord, provider string) (runRecord, string, string, error) {
	model := original.Model
	if provider == "" {
		route, err := RouteModel(dataDir, RouteRequest{Prompt: original.Prompt})
		if err != nil {
			return runRecord{}, "", "", err
		}
		if route.Provider == "" {
			return runRecord{}, "", "", fmt.Errorf("no provider available to route this run")
		}
		provider, model = route.Provider, route.Model
	}
	runtimeLabel := "provider:" + provider
	newRunID := "run_" + hashID(workspaceID, original.IssueID, nowUTC())[:12]
	retried := newProviderRunRecord(dataDir, workspaceID, original.IssueID, newRunID, runtimeLabel, model, original.Prompt, "")
	retried.Status = "queued"
	retried.RunbookID = original.RunbookID
	retried.Worktree = original.Worktree
	retried.GuidancePaths = append([]string{}, original.GuidancePaths...)
	originRunID := original.RunID
	retried.RetryOf = &originRunID
	if err := saveRunRecord(dataDir, retried); err != nil {
		return runRecord{}, "", "", err
	}
	return retried, provider, model, nil
}

// startProviderRetry records the retry's activity and runs it to its terminal status.
// It runs outside the origin's lock: the model call can take a while, and
// executeProviderRun locks only the new run.
func startProviderRetry(dataDir string, original runRecord, retried *runRecord, provider, model string) {
	runtimeLabel := "provider:" + provider
	_ = appendRunActivityWithActor(
		dataDir, retried.WorkspaceID, retried.IssueID, retried.RunID, "run.retried",
		fmt.Sprintf("Retried %s run for %s", original.Runtime, original.IssueID),
		activityActor{
			Kind:    "agent",
			Name:    provider,
			Runtime: ptr(runtimeLabel),
			Model:   ptr(model),
			Key:     "agent:" + runtimeLabel + ":" + model,
			Label:   runtimeLabel + ":" + model,
		},
		map[string]any{"previous_run_id": original.RunID, "runtime": runtimeLabel, "model": model},
	)
	executeProviderRun(dataDir, retried, provider, model, original.Prompt)
}
