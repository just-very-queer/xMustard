package workspaceops

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"xmustard/api-go/internal/rustcore"
)

type workspaceSnapshot struct {
	ScannerVersion int                   `json:"scanner_version"`
	Workspace      workspaceRecord       `json:"workspace"`
	Summary        map[string]int        `json:"summary"`
	Issues         []issueRecord         `json:"issues"`
	Signals        []discoverySignal     `json:"signals"`
	Sources        []sourceRecord        `json:"sources"`
	DriftSummary   map[string]int        `json:"drift_summary"`
	Runtimes       []runtimeCapabilities `json:"runtimes"`
	RunTargets     []RepoTargetRecord    `json:"run_targets"`
	VerifyTargets  []RepoTargetRecord    `json:"verify_targets"`
	ProjectInfo    *ProjectInfoRecord    `json:"project_info,omitempty"`
	LatestLedger   *string               `json:"latest_ledger"`
	LatestVerdicts *string               `json:"latest_verdicts"`
	GeneratedAt    string                `json:"generated_at"`
}

type workspaceRecord struct {
	WorkspaceID  string  `json:"workspace_id"`
	Name         string  `json:"name"`
	RootPath     string  `json:"root_path"`
	LatestScanAt *string `json:"latest_scan_at"`
	CreatedAt    *string `json:"created_at,omitempty"`
	UpdatedAt    *string `json:"updated_at,omitempty"`
	// RegisterRoot and RegisteredBy are set when a non-admin principal registered
	// the root under XMUSTARD_REGISTER_ROOTS, and never change afterwards. RootPath
	// is then fully resolved, and every use of it re-checks the registration
	// (verifyRegisteredRoot).
	RegisterRoot string `json:"register_root,omitempty"`
	RegisteredBy string `json:"registered_by,omitempty"`
}

type issueRecord struct {
	BugID                string        `json:"bug_id"`
	Title                string        `json:"title"`
	Severity             string        `json:"severity"`
	IssueStatus          string        `json:"issue_status"`
	Source               string        `json:"source"`
	SourceDoc            *string       `json:"source_doc"`
	DocStatus            string        `json:"doc_status"`
	CodeStatus           string        `json:"code_status"`
	Summary              *string       `json:"summary"`
	Impact               *string       `json:"impact"`
	Evidence             []evidenceRef `json:"evidence"`
	VerificationEvidence []evidenceRef `json:"verification_evidence"`
	TestsAdded           []string      `json:"tests_added"`
	TestsPassed          []string      `json:"tests_passed"`
	DriftFlags           []string      `json:"drift_flags"`
	Labels               []string      `json:"labels"`
	Notes                *string       `json:"notes"`
	VerifiedAt           *string       `json:"verified_at"`
	VerifiedBy           *string       `json:"verified_by"`
	NeedsFollowup        bool          `json:"needs_followup"`
	ReviewReadyCount     int           `json:"review_ready_count"`
	ReviewReadyRuns      []string      `json:"review_ready_runs"`
	Fingerprint          *string       `json:"fingerprint"`
	UpdatedAt            string        `json:"updated_at"`
}

type evidenceRef struct {
	Path           string  `json:"path"`
	Line           *int    `json:"line,omitempty"`
	Excerpt        *string `json:"excerpt,omitempty"`
	NormalizedPath *string `json:"normalized_path,omitempty"`
	PathExists     *bool   `json:"path_exists,omitempty"`
	PathScope      *string `json:"path_scope,omitempty"`
}

type verificationProfileRecord = rustcore.VerificationProfileInput

type activityRecord struct {
	ActivityID  string         `json:"activity_id"`
	WorkspaceID string         `json:"workspace_id"`
	EntityType  string         `json:"entity_type"`
	EntityID    string         `json:"entity_id"`
	Action      string         `json:"action"`
	Summary     string         `json:"summary"`
	Actor       activityActor  `json:"actor"`
	IssueID     *string        `json:"issue_id,omitempty"`
	RunID       *string        `json:"run_id,omitempty"`
	Details     map[string]any `json:"details"`
	CreatedAt   string         `json:"created_at"`
}

type activityActor struct {
	Kind    string  `json:"kind"`
	Name    string  `json:"name"`
	Runtime *string `json:"runtime,omitempty"`
	Model   *string `json:"model,omitempty"`
	Key     string  `json:"key"`
	Label   string  `json:"label"`
}

func verificationProfileHistoryPath(dataDir string, workspaceID string) string {
	return filepath.Join(dataDir, "workspaces", workspaceID, "verification_profile_history.json")
}

func RunIssueVerificationProfile(
	ctx context.Context,
	dataDir string,
	workspaceID string,
	issueID string,
	profileID string,
	runID string,
) (*rustcore.VerificationProfileResult, error) {
	snapshot, err := loadSnapshot(dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	snapshotPath := filepath.Join(dataDir, "workspaces", workspaceID, "snapshot.json")

	issueIndex := -1
	for idx := range snapshot.Issues {
		if snapshot.Issues[idx].BugID == issueID {
			issueIndex = idx
			break
		}
	}
	if issueIndex == -1 {
		return nil, os.ErrNotExist
	}

	profilesPath := filepath.Join(dataDir, "workspaces", workspaceID, "verification_profiles.json")
	var profiles []verificationProfileRecord
	if err := readJSON(profilesPath, &profiles); err != nil {
		return nil, fmt.Errorf("load verification profiles: %w", err)
	}

	var profile *verificationProfileRecord
	for idx := range profiles {
		if profiles[idx].ProfileID == profileID {
			profile = &profiles[idx]
			break
		}
	}
	if profile == nil {
		return nil, os.ErrNotExist
	}

	result, err := rustcore.RunVerificationProfile(ctx, snapshot.Workspace.RootPath, *profile, runID, issueID)
	if err != nil {
		return nil, err
	}
	result.ProfileName = profile.Name
	result.IssueID = &issueID
	if runID != "" {
		result.RunID = &runID
	}
	result.ChecklistResults = buildVerificationChecklistResults(*profile, result)
	result.Confidence = scoreVerificationResultConfidence(result)
	if result.ExecutionID == "" {
		sum := sha1.Sum([]byte(fmt.Sprintf("%s:%s:%s:%s", workspaceID, issueID, profile.ProfileID, nowUTC())))
		result.ExecutionID = "vpr_" + hex.EncodeToString(sum[:])[:12]
	}

	if result.CoverageResult != nil {
		if err := saveCoverageResult(dataDir, result.CoverageResult); err != nil {
			return nil, err
		}
		if err := appendActivity(dataDir, workspaceID, issueID, runID, "coverage.parsed",
			fmt.Sprintf("Parsed coverage report: %.1f%% lines", result.CoverageResult.LineCoverage),
			map[string]any{
				"profile_id":    profile.ProfileID,
				"line_coverage": result.CoverageResult.LineCoverage,
				"files_covered": result.CoverageResult.FilesCovered,
			},
		); err != nil {
			return nil, err
		}
	}

	issue := snapshot.Issues[issueIndex]
	// Only a decisive pass feeds the issue-level signal (WS-N27). An `unverified`
	// profile (a timed-out step, a step that could not start, a missing coverage
	// report) has success true on the wire, so reading Success alone would record
	// the command under TestsPassed as if it ran green.
	if verificationOutcomePassed(result) {
		issue.TestsPassed = appendUnique(issue.TestsPassed, profile.TestCommand)
	}
	if result.CoverageReportPath != nil && *result.CoverageReportPath != "" {
		relativePath := relativeToWorkspace(snapshot.Workspace.RootPath, *result.CoverageReportPath)
		evidence := evidenceRef{
			Path: relativePath,
		}
		evidence.NormalizedPath = &relativePath
		pathExists := fileExists(*result.CoverageReportPath)
		evidence.PathExists = &pathExists
		pathScope := "repo-relative"
		evidence.PathScope = &pathScope
		if result.CoverageResult != nil {
			excerpt := fmt.Sprintf(
				"coverage %.2f%% (%d/%d lines)",
				result.CoverageResult.LineCoverage,
				result.CoverageResult.LinesCovered,
				result.CoverageResult.LinesTotal,
			)
			evidence.Excerpt = &excerpt
		}
		issue.VerificationEvidence = append(issue.VerificationEvidence, evidence)
	}
	issue.UpdatedAt = nowUTC()
	snapshot.Issues[issueIndex] = issue
	if err := writeJSON(snapshotPath, snapshot); err != nil {
		return nil, fmt.Errorf("save snapshot: %w", err)
	}
	history, err := loadVerificationProfileHistory(dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	history = append(history, *result)
	if err := saveVerificationProfileHistory(dataDir, workspaceID, history); err != nil {
		return nil, err
	}

	if err := appendActivity(dataDir, workspaceID, issueID, runID, "verification.profile_run",
		fmt.Sprintf("Ran verification profile %s (%s)", profile.Name, verificationOutcomeLabel(result)),
		map[string]any{
			"profile_id":           profile.ProfileID,
			"attempt_count":        result.AttemptCount,
			"success":              result.Success,
			"outcome":              verificationOutcome(result),
			"confidence":           result.Confidence,
			"checklist_results":    result.ChecklistResults,
			"coverage_report_path": result.CoverageReportPath,
		},
	); err != nil {
		return nil, err
	}

	return result, nil
}

func ListVerificationProfileHistory(dataDir string, workspaceID string, profileID string, issueID string) ([]rustcore.VerificationProfileResult, error) {
	if _, err := loadSnapshot(dataDir, workspaceID); err != nil {
		return nil, err
	}
	items, err := loadVerificationProfileHistory(dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	filtered := make([]rustcore.VerificationProfileResult, 0, len(items))
	for _, item := range items {
		if profileID != "" && item.ProfileID != profileID {
			continue
		}
		if issueID != "" && (item.IssueID == nil || *item.IssueID != issueID) {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered, nil
}

func loadVerificationProfileHistory(dataDir string, workspaceID string) ([]rustcore.VerificationProfileResult, error) {
	path := verificationProfileHistoryPath(dataDir, workspaceID)
	var items []rustcore.VerificationProfileResult
	if err := readJSON(path, &items); err != nil {
		if os.IsNotExist(err) {
			return []rustcore.VerificationProfileResult{}, nil
		}
		return nil, err
	}
	slices.SortFunc(items, func(a, b rustcore.VerificationProfileResult) int {
		if a.CreatedAt > b.CreatedAt {
			return -1
		}
		if a.CreatedAt < b.CreatedAt {
			return 1
		}
		return 0
	})
	return items, nil
}

func saveVerificationProfileHistory(dataDir string, workspaceID string, items []rustcore.VerificationProfileResult) error {
	slices.SortFunc(items, func(a, b rustcore.VerificationProfileResult) int {
		if a.CreatedAt > b.CreatedAt {
			return -1
		}
		if a.CreatedAt < b.CreatedAt {
			return 1
		}
		return 0
	})
	if err := writeJSON(verificationProfileHistoryPath(dataDir, workspaceID), items); err != nil {
		return err
	}
	// Mirror verification outcomes into the queryable PG index inline (best-effort,
	// no-op unless XMUSTARD_PG_DSN is set) so a verification is queryable in PG
	// immediately, with JSON remaining the durable source of truth.
	pgInlineMirrorVerifications(dataDir, workspaceID)
	return nil
}

func buildVerificationChecklistResults(profile verificationProfileRecord, result *rustcore.VerificationProfileResult) []rustcore.VerificationChecklistResult {
	coverageAvailable := result.CoverageResult != nil || (result.CoverageCommandResult != nil && result.CoverageCommandResult.Success)
	// A checklist item is passed only for a decisive pass (WS-N27). An `unverified`
	// profile (a timed-out step, one that could not start, a missing coverage
	// report) keeps success true on the wire, so reading it alone would report a
	// clean pass for a step that never proved anything.
	passed := verificationOutcomePassed(result)
	results := []rustcore.VerificationChecklistResult{
		{
			ItemID: "system:test-command",
			Title:  "Verification command passes",
			Kind:   "system",
			Passed: passed,
		},
	}
	if len(result.Attempts) > 0 {
		if passed {
			details := "Latest verification attempt succeeded."
			results[0].Details = &details
		} else if verificationOutcome(result) == rustcore.VerificationOutcomeUnverified {
			details := "Verification is unverified (a step timed out, could not start, or its required artifact is missing); it is not a pass."
			results[0].Details = &details
		} else if latest := result.Attempts[len(result.Attempts)-1]; latest.StderrExcerpt != "" {
			details := latest.StderrExcerpt
			results[0].Details = &details
		}
	}
	if profile.CoverageCommand != nil || profile.CoverageReportPath != nil {
		var details *string
		if coverageAvailable {
			if result.CoverageReportPath != nil {
				detail := *result.CoverageReportPath
				details = &detail
			}
		} else {
			detail := "No coverage artifact was produced."
			details = &detail
		}
		results = append(results, rustcore.VerificationChecklistResult{
			ItemID:  "system:coverage-artifact",
			Title:   "Coverage artifact is produced",
			Kind:    "system",
			Passed:  coverageAvailable,
			Details: details,
		})
	}
	for idx, item := range profile.ChecklistItems {
		itemPassed := passed
		detailText := "Verification completed successfully."
		if containsCoverageWord(item) {
			itemPassed = coverageAvailable
			if coverageAvailable {
				detailText = "Coverage data was captured."
			} else {
				detailText = "Coverage data is still missing."
			}
		} else if !itemPassed {
			if verificationOutcome(result) == rustcore.VerificationOutcomeUnverified {
				detailText = "Verification is unverified; it did not complete cleanly."
			} else {
				detailText = "Verification did not complete cleanly."
			}
		}
		details := detailText
		results = append(results, rustcore.VerificationChecklistResult{
			ItemID:  fmt.Sprintf("custom:%d", idx+1),
			Title:   item,
			Kind:    "custom",
			Passed:  itemPassed,
			Details: &details,
		})
	}
	return results
}

func scoreVerificationResultConfidence(result *rustcore.VerificationProfileResult) string {
	if !verificationOutcomePassed(result) {
		return "low"
	}
	for _, item := range result.ChecklistResults {
		if !item.Passed {
			return "medium"
		}
	}
	if result.AttemptCount <= 1 {
		return "high"
	}
	return "medium"
}

// verificationOutcome is a profile result's closed pass|fail|unverified verdict: the
// recorded outcome when there is one, else derived from its success flag, with a
// timeout always reading unverified (WS-N27; see rustcore.NormalizeVerificationOutcome).
func verificationOutcome(result *rustcore.VerificationProfileResult) string {
	var exitCode *int
	if latest := lastVerificationAttempt(*result); latest != nil {
		exitCode = latest.ExitCode
	}
	return rustcore.NormalizeVerificationOutcome(result.Outcome, result.Success, profileTimedOut(*result), exitCode)
}

// verificationOutcomePassed reports whether a profile result is a decisive pass, the
// only outcome that may feed the issue-level signal (TestsPassed, the checklist and the
// confidence score). An older record with no outcome derives it from its success flag.
func verificationOutcomePassed(result *rustcore.VerificationProfileResult) bool {
	return verificationOutcome(result) == rustcore.VerificationOutcomePass
}

// verificationOutcomeLabel is the word the profile_run activity summary uses: a pass is
// "passed", a decisive failure "failed", anything else (a timeout, a step that could not
// start, a missing coverage report) "unverified".
func verificationOutcomeLabel(result *rustcore.VerificationProfileResult) string {
	switch verificationOutcome(result) {
	case rustcore.VerificationOutcomePass:
		return "passed"
	case rustcore.VerificationOutcomeFail:
		return "failed"
	default:
		return "unverified"
	}
}

func containsCoverageWord(value string) bool {
	lower := strings.ToLower(value)
	return strings.Contains(lower, "coverage")
}

// readJSON decodes one JSON file into target. A decode failure names the file and the
// byte offset json reported, so a corrupt store says which file to repair and where in
// it. An os.ReadFile failure is returned unwrapped, so callers keep their
// errors.Is(err, os.ErrNotExist) and errors.Is(err, os.ErrPermission) branches.
func readJSON(path string, target any) error {
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(content, target); err != nil {
		return fmt.Errorf("%s: %w", jsonDecodeSite(path, err), err)
	}
	return nil
}

// jsonDecodeSite names the file and, when encoding/json located the failure, its byte
// offset. A syntax error and a type error both carry one; any other decode error (a
// custom Unmarshaler's) has no position to report.
func jsonDecodeSite(path string, err error) string {
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return fmt.Sprintf("%s at offset %d", path, syntaxErr.Offset)
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return fmt.Sprintf("%s at offset %d", path, typeErr.Offset)
	}
	return path
}

func writeJSON(path string, payload any) error {
	tempPath, err := stageJSON(path, payload)
	if err != nil {
		return err
	}
	return commitStagedJSON(path, tempPath)
}

// stageJSON writes payload to a temporary file beside path and returns its name,
// WITHOUT replacing path. It is writeJSON's first half, for a caller that must let an
// operation it is recording commit before the file appears: the caller renames the
// staged file into place with commitStagedJSON once that operation has committed, and
// removes it when it has not, so a failed commit never leaves the new content on disk.
func stageJSON(path string, payload any) (string, error) {
	content, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return "", err
	}
	tempPath := temp.Name()
	if _, err := temp.Write(content); err != nil {
		_ = temp.Close()
		_ = os.Remove(tempPath)
		return "", err
	}
	// fsync before the rename: otherwise a crash can leave the new name pointing at
	// an empty or partial file.
	if err := syncFile(temp); err != nil {
		_ = temp.Close()
		_ = os.Remove(tempPath)
		return "", err
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return "", err
	}
	return tempPath, nil
}

// commitStagedJSON renames a file stageJSON wrote into place and flushes the directory
// entry. A rename that fails removes the staged file, so a caller that reports the
// failure leaves nothing behind.
func commitStagedJSON(path, tempPath string) error {
	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncFile flushes a written store file to stable storage; tests count its calls.
var syncFile = (*os.File).Sync

// memoryPolicyWriteHook runs inside SetMemoryPolicy's transaction after the event is
// appended, before the commit; tests set it to fail that transaction.
var memoryPolicyWriteHook func() error

func saveCoverageResult(dataDir string, result *rustcore.CoverageResult) error {
	path := filepath.Join(dataDir, "coverage", result.ResultID+".json")
	return writeJSON(path, result)
}

// writeActivityRecord appends one record to the workspace's activity.jsonl. Every
// append*Activity helper builds its record and funnels through this single sink
// instead of repeating the open-append-marshal-write block.
func writeActivityRecord(dataDir string, workspaceID string, record activityRecord) error {
	path := filepath.Join(dataDir, "workspaces", workspaceID, "activity.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	handle, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer handle.Close()
	payload, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = handle.Write(append(payload, '\n'))
	return err
}

func appendActivity(dataDir string, workspaceID string, issueID string, runID string, action string, summary string, details map[string]any) error {
	createdAt := nowUTC()
	record := activityRecord{
		ActivityID:  hashID(workspaceID, "issue", issueID, action, createdAt),
		WorkspaceID: workspaceID,
		EntityType:  "issue",
		EntityID:    issueID,
		Action:      action,
		Summary:     summary,
		Actor:       systemActor(),
		Details:     details,
		CreatedAt:   createdAt,
	}
	record.IssueID = &issueID
	if runID != "" {
		record.RunID = &runID
	}
	return writeActivityRecord(dataDir, workspaceID, record)
}

func appendUnique(items []string, value string) []string {
	if value == "" || slices.Contains(items, value) {
		return items
	}
	return append(items, value)
}

func relativeToWorkspace(workspaceRoot string, target string) string {
	relative, err := filepath.Rel(workspaceRoot, target)
	if err != nil {
		return target
	}
	return relative
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func hashID(parts ...string) string {
	hash := sha1.Sum([]byte(fmt.Sprint(parts)))
	return hex.EncodeToString(hash[:])[:16]
}

func systemActor() activityActor {
	return activityActor{
		Kind:  "system",
		Name:  "system",
		Key:   "system:system",
		Label: "system",
	}
}
