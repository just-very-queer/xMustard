package workspaceops

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xmustard/api-go/internal/rustcore"
)

// Goal logic lives in the Rust core (rust-core/src/goalruntime.rs, the
// `xmustard-core goal` CLI). This file is the Go delivery shim: it owns request
// shaping and workspace validation, then delegates create/list/get/iterate/
// status/ledger/context to the single Rust implementation over the shared
// goals.json / goal_iterations / ledger contract. The types below are the wire
// contract; they intentionally match the Rust serde structs.

const (
	GoalStatusDraft    = "draft"
	GoalStatusActive   = "active"
	GoalStatusBlocked  = "blocked"
	GoalStatusComplete = "complete"
	GoalStatusArchived = "archived"
)

type GoalEvidence struct {
	Kind      string `json:"kind"`
	Label     string `json:"label,omitempty"`
	Command   string `json:"command,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
	Path      string `json:"path,omitempty"`
	URL       string `json:"url,omitempty"`
	Notes     string `json:"notes,omitempty"`
	CreatedAt string `json:"created_at"`
}

type GoalIterationRecord struct {
	IterationID string `json:"iteration_id"`
	GoalID      string `json:"goal_id"`
	Role        string `json:"role,omitempty"`
	// Author is the authenticated principal that appended the iteration, stamped
	// by the caller. A human approver distinct from every author must approve a
	// skipped goal (WS-N27).
	Author string `json:"author,omitempty"`
	// AuthorOwner is the owner of the principal above, also stamped by the caller.
	// One person can hold several tokens, so self-approval compares owners too.
	AuthorOwner  string         `json:"author_owner,omitempty"`
	Summary      string         `json:"summary"`
	Outcome      string         `json:"outcome,omitempty"`
	Runtime      string         `json:"runtime,omitempty"`
	Model        string         `json:"model,omitempty"`
	FilesTouched []string       `json:"files_touched,omitempty"`
	Evidence     []GoalEvidence `json:"evidence,omitempty"`
	CreatedAt    string         `json:"created_at"`
}

type GoalRecord struct {
	GoalID      string `json:"goal_id"`
	WorkspaceID string `json:"workspace_id"`
	Title       string `json:"title"`
	Objective   string `json:"objective"`
	// CreatedBy is the authenticated principal that created the goal, stamped by
	// the caller. A human approver must be a different principal (WS-N27).
	CreatedBy string `json:"created_by,omitempty"`
	// CreatedByOwner is the owner of the principal above, also stamped by the
	// caller; self-approval compares owners too.
	CreatedByOwner         string   `json:"created_by_owner,omitempty"`
	Status                 string   `json:"status"`
	AcceptanceCriteria     []string `json:"acceptance_criteria,omitempty"`
	CurrentTranche         string   `json:"current_tranche,omitempty"`
	AllowedSurface         []string `json:"allowed_surface,omitempty"`
	VerificationCommands   []string `json:"verification_commands,omitempty"`
	VerificationProfileIDs []string `json:"verification_profile_ids,omitempty"`
	RuntimePreference      string   `json:"runtime_preference,omitempty"`
	PreferredModel         string   `json:"preferred_model,omitempty"`
	ResumptionNotes        string   `json:"resumption_notes,omitempty"`
	VerificationStatus     string   `json:"verification_status,omitempty"`
	// Approvals is the human approvers' decisions, written only by ApproveGoal and
	// read by the completion gate; evidence is never an approval basis (WS-N27).
	Approvals   []GoalApproval `json:"approvals,omitempty"`
	Evidence    []GoalEvidence `json:"evidence,omitempty"`
	CreatedAt   string         `json:"created_at"`
	UpdatedAt   string         `json:"updated_at"`
	CompletedAt *string        `json:"completed_at,omitempty"`
	// Withheld is set on the record a refused `complete` returns: the requested
	// status did not take effect (WS-N27). It is never persisted.
	Withheld bool `json:"withheld,omitempty"`
}

// The closed goal verification statuses (WS-N27). Only "pass" lets a goal
// complete on verification evidence; a skip or timeout leaves "unverified".
const (
	GoalVerificationPass       = "pass"
	GoalVerificationFail       = "fail"
	GoalVerificationUnverified = "unverified"
)

type GoalCreateRequest struct {
	Title                  string   `json:"title"`
	Objective              string   `json:"objective"`
	AcceptanceCriteria     []string `json:"acceptance_criteria,omitempty"`
	CurrentTranche         string   `json:"current_tranche,omitempty"`
	AllowedSurface         []string `json:"allowed_surface,omitempty"`
	VerificationCommands   []string `json:"verification_commands,omitempty"`
	VerificationProfileIDs []string `json:"verification_profile_ids,omitempty"`
	RuntimePreference      string   `json:"runtime_preference,omitempty"`
	PreferredModel         string   `json:"preferred_model,omitempty"`
	ResumptionNotes        string   `json:"resumption_notes,omitempty"`
	// CreatedBy is stamped by the delivery layer from the authenticated caller, not
	// read from the request body, so a proposer cannot claim another principal.
	CreatedBy string `json:"created_by,omitempty"`
	// CreatedByOwner, likewise, is the authenticated caller's owner (WS-N27).
	CreatedByOwner string `json:"created_by_owner,omitempty"`
}

type GoalStatusUpdateRequest struct {
	Status                    string `json:"status"`
	VerificationSkippedReason string `json:"verification_skipped_reason,omitempty"`
	// HumanApproved attests that the caller is acting as a human approver for a
	// skipped/unverified goal (WS-N27). It is honoured only when the request's
	// principal is a human approver (kind human, human-approver role, not open
	// mode); otherwise it is refused. An approval is what lets a skipped goal
	// reach complete; a skip reason alone never does.
	HumanApproved bool `json:"human_approved,omitempty"`
	// ApprovalNote is free text recorded with the human approval.
	ApprovalNote string `json:"approval_note,omitempty"`
}

type GoalIterationAppendRequest struct {
	Role         string         `json:"role,omitempty"`
	Summary      string         `json:"summary"`
	Outcome      string         `json:"outcome,omitempty"`
	Runtime      string         `json:"runtime,omitempty"`
	Model        string         `json:"model,omitempty"`
	FilesTouched []string       `json:"files_touched,omitempty"`
	Evidence     []GoalEvidence `json:"evidence,omitempty"`
	// Author is stamped by the delivery layer from the authenticated caller, not
	// read from the request body (WS-N27).
	Author string `json:"author,omitempty"`
	// AuthorOwner is stamped the same way (WS-N27).
	AuthorOwner string `json:"author_owner,omitempty"`
}

func ListGoals(dataDir string, workspaceID string) ([]GoalRecord, error) {
	if _, err := loadSnapshot(dataDir, workspaceID); err != nil {
		return nil, err
	}
	root, err := goalDataRoot(dataDir)
	if err != nil {
		return nil, err
	}
	out, err := rustcore.RunGoalCommand("list", root, workspaceID)
	if err != nil {
		return nil, mapGoalError(err)
	}
	var goals []GoalRecord
	if err := json.Unmarshal(out, &goals); err != nil {
		return nil, fmt.Errorf("decode goals: %w", err)
	}
	return goals, nil
}

func CreateGoal(dataDir string, workspaceID string, request GoalCreateRequest) (*GoalRecord, error) {
	if _, err := loadSnapshot(dataDir, workspaceID); err != nil {
		return nil, err
	}
	root, err := goalDataRoot(dataDir)
	if err != nil {
		return nil, err
	}
	reqPath, cleanup, err := writeGoalRequest(request)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	out, err := rustcore.RunGoalCommand("create", root, workspaceID, reqPath)
	if err != nil {
		return nil, mapGoalError(err)
	}
	var wrapped struct {
		Goal GoalRecord `json:"goal"`
	}
	if err := json.Unmarshal(out, &wrapped); err != nil {
		return nil, fmt.Errorf("decode created goal: %w", err)
	}
	return &wrapped.Goal, nil
}

func GetGoal(dataDir string, workspaceID string, goalID string) (*GoalRecord, error) {
	if _, err := loadSnapshot(dataDir, workspaceID); err != nil {
		return nil, err
	}
	root, err := goalDataRoot(dataDir)
	if err != nil {
		return nil, err
	}
	out, err := rustcore.RunGoalCommand("get", root, workspaceID, goalID)
	if err != nil {
		return nil, mapGoalError(err)
	}
	var goal GoalRecord
	if err := json.Unmarshal(out, &goal); err != nil {
		return nil, fmt.Errorf("decode goal: %w", err)
	}
	return &goal, nil
}

// GoalApproval is a human approver's decision recorded against a goal (WS-N27).
// Skip is not approve: only this record lets a skipped/unverified goal complete.
// The fields are for display; the core derives them from the authenticated token
// when one is written, so a caller cannot assert them.
type GoalApproval struct {
	Approver  string `json:"approver"`
	Owner     string `json:"owner,omitempty"`
	Assurance string `json:"assurance,omitempty"`
	Note      string `json:"note,omitempty"`
	At        string `json:"at,omitempty"`
	// Authenticated is true only for an approval the core recorded after
	// authenticating the approver's bearer token. The gate counts only these.
	Authenticated bool `json:"authenticated,omitempty"`
}

// ApproveGoal records a human approver's approval and completes a goal that was
// pending on a skip. The approver is not asserted: `token`, read from
// `tokenSource` (Terminal, File, Environment or Bearer), is authenticated by the
// core against the data dir's token store, the same check the HTTP route makes.
//
// The request carries a raw bearer token, so it never touches a file: it is piped
// to the core's standard input. A temp file under the system temp dir would be
// readable by any process of the same user for the duration of the call, and a
// crash between the write and the cleanup would leave the token behind, which
// breaks the WS-57 guarantee that a presence-only token is never held anywhere an
// agent process reads (WS-N27).
func ApproveGoal(dataDir string, workspaceID string, goalID string, token string, tokenSource string, note string) (*GoalRecord, error) {
	if _, err := loadSnapshot(dataDir, workspaceID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("a goal approval needs the approver's bearer token: %w", ErrInvalidInput)
	}
	root, err := goalDataRoot(dataDir)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(map[string]any{
		"token":        strings.TrimSpace(token),
		"token_source": strings.TrimSpace(tokenSource),
		"note":         note,
	})
	if err != nil {
		return nil, fmt.Errorf("encode goal approval: %w", err)
	}
	out, err := rustcore.RunGoalCommandWithStdin(string(payload), "approve", root, workspaceID, goalID)
	if err != nil {
		return nil, mapGoalError(err)
	}
	var goal GoalRecord
	if err := json.Unmarshal(out, &goal); err != nil {
		return nil, fmt.Errorf("decode approved goal: %w", err)
	}
	return &goal, nil
}

func UpdateGoalStatus(dataDir string, workspaceID string, goalID string, request GoalStatusUpdateRequest) (*GoalRecord, error) {
	if _, err := loadSnapshot(dataDir, workspaceID); err != nil {
		return nil, err
	}
	root, err := goalDataRoot(dataDir)
	if err != nil {
		return nil, err
	}
	args := []string{"status", root, workspaceID, goalID, strings.TrimSpace(request.Status)}
	if reason := strings.TrimSpace(request.VerificationSkippedReason); reason != "" {
		args = append(args, reason)
	}
	out, err := rustcore.RunGoalCommand(args...)
	if err != nil {
		return nil, mapGoalError(err)
	}
	var goal GoalRecord
	if err := json.Unmarshal(out, &goal); err != nil {
		return nil, fmt.Errorf("decode updated goal: %w", err)
	}
	return &goal, nil
}

func AppendGoalIteration(dataDir string, workspaceID string, goalID string, request GoalIterationAppendRequest) (*GoalIterationRecord, error) {
	if _, err := loadSnapshot(dataDir, workspaceID); err != nil {
		return nil, err
	}
	root, err := goalDataRoot(dataDir)
	if err != nil {
		return nil, err
	}
	reqPath, cleanup, err := writeGoalRequest(request)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	out, err := rustcore.RunGoalCommand("iterate", root, workspaceID, goalID, reqPath)
	if err != nil {
		return nil, mapGoalError(err)
	}
	var wrapped struct {
		Iteration GoalIterationRecord `json:"iteration"`
	}
	if err := json.Unmarshal(out, &wrapped); err != nil {
		return nil, fmt.Errorf("decode iteration: %w", err)
	}
	return &wrapped.Iteration, nil
}

func ReadGoalLedger(dataDir string, workspaceID string, goalID string) (string, error) {
	if _, err := loadSnapshot(dataDir, workspaceID); err != nil {
		return "", err
	}
	root, err := goalDataRoot(dataDir)
	if err != nil {
		return "", err
	}
	out, err := rustcore.RunGoalCommand("ledger", root, workspaceID, goalID)
	if err != nil {
		return "", mapGoalError(err)
	}
	return string(out), nil
}

func BuildGoalContextPacket(dataDir string, workspaceID string, goalID string) (string, error) {
	if _, err := loadSnapshot(dataDir, workspaceID); err != nil {
		return "", err
	}
	root, err := goalDataRoot(dataDir)
	if err != nil {
		return "", err
	}
	out, err := rustcore.RunGoalCommand("context", root, workspaceID, goalID)
	if err != nil {
		return "", mapGoalError(err)
	}
	return string(out), nil
}

// goalDataRoot returns an absolute data dir. The Rust binary runs with its own
// working directory, so a relative dataDir must be resolved before handing off.
func goalDataRoot(dataDir string) (string, error) {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return "", fmt.Errorf("resolve data dir %q: %w", dataDir, err)
	}
	return abs, nil
}

// writeGoalRequest serializes a non-secret create/iterate request to a temp file for
// the Rust CLI to read, and returns a cleanup func. A request carrying a credential
// (the approval token) is never written here: it goes to the core on stdin instead
// (see ApproveGoal).
func writeGoalRequest(payload any) (string, func(), error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", func() {}, fmt.Errorf("encode goal request: %w", err)
	}
	file, err := os.CreateTemp("", "xmustard-goal-req-*.json")
	if err != nil {
		return "", func() {}, fmt.Errorf("create goal request file: %w", err)
	}
	cleanup := func() { _ = os.Remove(file.Name()) }
	if _, err := file.Write(body); err != nil {
		_ = file.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("write goal request file: %w", err)
	}
	if err := file.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("close goal request file: %w", err)
	}
	return file.Name(), cleanup, nil
}

// mapGoalError translates the Rust "not found" signal into os.ErrNotExist so the
// HTTP handlers keep returning 404 for missing goals.
func mapGoalError(err error) error {
	if errors.Is(err, rustcore.ErrGoalNotFound) {
		return os.ErrNotExist
	}
	return err
}
