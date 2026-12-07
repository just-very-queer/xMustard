package rustcore

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Verification outcomes (WS-N27, OQ-N27 default): a required step's result is
// pass only when its command exited zero. A fail is decisive; an unverified step
// (timed out, could not start, missing or unreadable evidence) never counts as a
// pass and never promotes. An absent outcome on an older record reads as
// unverified, never pass.
const (
	VerificationOutcomePass       = "pass"
	VerificationOutcomeFail       = "fail"
	VerificationOutcomeUnverified = "unverified"
)

type VerificationCommandResult struct {
	Command  string `json:"command"`
	Cwd      string `json:"cwd"`
	ExitCode *int   `json:"exit_code"`
	Success  bool   `json:"success"`
	TimedOut bool   `json:"timed_out"`
	// Outcome is the closed pass|fail|unverified verdict. Empty on a record
	// written before WS-N27; NormalizeVerificationOutcome then derives it from the
	// success flag, and a timeout always reads unverified, never pass.
	Outcome       string `json:"outcome,omitempty"`
	DurationMS    int64  `json:"duration_ms"`
	StdoutExcerpt string `json:"stdout_excerpt"`
	StderrExcerpt string `json:"stderr_excerpt"`
	CreatedAt     string `json:"created_at"`
}

type VerificationProfileInput struct {
	ProfileID          string   `json:"profile_id"`
	WorkspaceID        string   `json:"workspace_id"`
	Name               string   `json:"name"`
	Description        string   `json:"description"`
	TestCommand        string   `json:"test_command"`
	CoverageCommand    *string  `json:"coverage_command"`
	CoverageReportPath *string  `json:"coverage_report_path"`
	CoverageFormat     string   `json:"coverage_format"`
	MaxRuntimeSeconds  int64    `json:"max_runtime_seconds"`
	RetryCount         int64    `json:"retry_count"`
	SourcePaths        []string `json:"source_paths"`
	ChecklistItems     []string `json:"checklist_items"`
	BuiltIn            bool     `json:"built_in"`
	CreatedAt          string   `json:"created_at"`
	UpdatedAt          string   `json:"updated_at"`
}

type VerificationChecklistResult struct {
	ItemID  string  `json:"item_id"`
	Title   string  `json:"title"`
	Kind    string  `json:"kind"`
	Passed  bool    `json:"passed"`
	Details *string `json:"details,omitempty"`
}

type VerificationProfileResult struct {
	ProfileID    string                      `json:"profile_id"`
	WorkspaceID  string                      `json:"workspace_id"`
	ExecutionID  string                      `json:"execution_id"`
	ProfileName  string                      `json:"profile_name"`
	IssueID      *string                     `json:"issue_id,omitempty"`
	RunID        *string                     `json:"run_id,omitempty"`
	Attempts     []VerificationCommandResult `json:"attempts"`
	AttemptCount int                         `json:"attempt_count"`
	Success      bool                        `json:"success"`
	// Outcome is the profile's closed pass|fail|unverified verdict, the fold of
	// every required step (unverified outranks fail so a timeout never reads as a
	// decisive failure). Empty on older records; normalized as unverified.
	Outcome               string                        `json:"outcome,omitempty"`
	CoverageCommandResult *VerificationCommandResult    `json:"coverage_command_result"`
	CoverageResult        *CoverageResult               `json:"coverage_result"`
	ChecklistResults      []VerificationChecklistResult `json:"checklist_results"`
	Confidence            string                        `json:"confidence"`
	CoverageReportPath    *string                       `json:"coverage_report_path"`
	CreatedAt             string                        `json:"created_at"`
}

// NormalizeVerificationOutcome maps a stored outcome to the closed vocabulary. A
// known outcome passes through, with a timeout demoted to unverified. A record with
// no outcome derives it from its flags, because a preserved older record that
// recorded a zero exit is positive evidence that step ran: success at no exit code or
// with a zero exit is a pass, a success-false record with no exit code and no timeout
// never started and is unverified, and any other recorded failure is a fail. A
// timeout always reads unverified regardless. An unknown string is never a pass.
func NormalizeVerificationOutcome(outcome string, success bool, timedOut bool, exitCode *int) string {
	switch strings.ToLower(strings.TrimSpace(outcome)) {
	case VerificationOutcomePass:
		if timedOut {
			return VerificationOutcomeUnverified
		}
		return VerificationOutcomePass
	case VerificationOutcomeFail:
		return VerificationOutcomeFail
	case VerificationOutcomeUnverified:
		return VerificationOutcomeUnverified
	case "":
		// No recorded outcome: derive it from the result flags below.
	default:
		// an unknown string is not a pass
		return VerificationOutcomeUnverified
	}
	if timedOut {
		return VerificationOutcomeUnverified
	}
	if success {
		return VerificationOutcomePass
	}
	// A step that failed with no exit code never reported a decisive failure: the
	// program could not start (WS-N27), so it is unverified, not a fail.
	if exitCode == nil {
		return VerificationOutcomeUnverified
	}
	return VerificationOutcomeFail
}

func RunVerificationCommand(ctx context.Context, workspaceRoot string, timeoutSeconds int, command string) (*VerificationCommandResult, error) {
	if timeoutSeconds < 1 {
		timeoutSeconds = 1
	}

	cmd := coreCommandContext(
		ctx,
		"run-verification-command",
		workspaceRoot,
		fmt.Sprintf("%d", timeoutSeconds),
		command,
	)

	stdout, stderr, over, err := runBoundedCmd(cmd)
	if err != nil {
		return nil, fmt.Errorf("rust-core run-verification-command failed: %w: %s", err, stderr)
	}
	if over {
		return nil, fmt.Errorf("rust-core run-verification-command: output too large")
	}

	var result VerificationCommandResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, fmt.Errorf("decode rust-core verification result: %w", err)
	}
	return &result, nil
}

func RunVerificationProfile(
	ctx context.Context,
	workspaceRoot string,
	profile VerificationProfileInput,
	runID string,
	issueID string,
) (*VerificationProfileResult, error) {
	profileBytes, err := json.Marshal(profile)
	if err != nil {
		return nil, fmt.Errorf("encode verification profile: %w", err)
	}

	profileFile, err := os.CreateTemp("", "xmustard-verification-profile-*.json")
	if err != nil {
		return nil, fmt.Errorf("create temp verification profile: %w", err)
	}
	defer os.Remove(profileFile.Name())

	if _, err := profileFile.Write(profileBytes); err != nil {
		_ = profileFile.Close()
		return nil, fmt.Errorf("write temp verification profile: %w", err)
	}
	if err := profileFile.Close(); err != nil {
		return nil, fmt.Errorf("close temp verification profile: %w", err)
	}

	args := []string{workspaceRoot, profileFile.Name()}
	if runID != "" {
		args = append(args, runID)
	}
	if issueID != "" {
		args = append(args, issueID)
	}

	cmd := coreCommandContext(ctx, "run-verification-profile", args...)

	stdout, stderr, over, err := runBoundedCmd(cmd)
	if err != nil {
		return nil, fmt.Errorf("rust-core run-verification-profile failed: %w: %s", err, stderr)
	}
	if over {
		return nil, fmt.Errorf("rust-core run-verification-profile: output too large")
	}

	var result VerificationProfileResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, fmt.Errorf("decode rust-core verification profile result: %w", err)
	}
	return &result, nil
}
