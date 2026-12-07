package main

import (
	"net/http"
	"strings"

	"xmustard/api-go/internal/workspaceops"
)

// Goals (platform): the /goal runtime's records, status, iterations, and its ledger
// (Markdown) and context packet (plain text).
var goalRoutes = []routeSpec{
	{"GET /api/workspaces/{workspace_id}/goals", wsCall(workspaceops.ListGoals, notFoundWorkspace)},
	{"POST /api/workspaces/{workspace_id}/goals", goalCreateCall()},
	{"GET /api/workspaces/{workspace_id}/goals/{goal_id}", itemCall("goal_id", workspaceops.GetGoal, notFoundResource)},
	{"PATCH /api/workspaces/{workspace_id}/goals/{goal_id}/status", goalStatusCall()},
	{"POST /api/workspaces/{workspace_id}/goals/{goal_id}/iterations", goalIterationCall()},
	{"GET /api/workspaces/{workspace_id}/goals/{goal_id}/ledger", goalText(workspaceops.ReadGoalLedger, "text/markdown; charset=utf-8")},
	{"GET /api/workspaces/{workspace_id}/goals/{goal_id}/context", goalText(workspaceops.BuildGoalContextPacket, "text/plain; charset=utf-8")},
}

// goalCallerID is the principal id to stamp on a goal record for the caller: the
// authenticated principal, or the open-mode identity when no credentials are
// configured. It is never read from the request body, so a caller cannot claim
// another principal's authorship or dodge the owner-distinct approval rule.
func goalCallerID(r *http.Request) string {
	if p := principalFromContext(r.Context()); p != nil {
		return p.ID
	}
	return workspaceops.OpenModeIdentity
}

// goalCreateCall creates a goal, stamping the authenticated caller as its
// proposer so an approval cannot come from that same principal (WS-N27).
func goalCreateCall() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body workspaceops.GoalCreateRequest
		if !decodeJSONBody(w, r, &body) {
			return
		}
		body.CreatedBy = goalCallerID(r)
		result, err := workspaceops.CreateGoal(dataDir(), r.PathValue("workspace_id"), body)
		reply(w, result, err, notFoundOrInvalid("Workspace not found"))
	}
}

// goalIterationCall appends an iteration, stamping the authenticated caller as
// its author so a human approver who wrote it cannot approve it (WS-N27).
func goalIterationCall() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body workspaceops.GoalIterationAppendRequest
		if !decodeJSONBody(w, r, &body) {
			return
		}
		body.Author = goalCallerID(r)
		result, err := workspaceops.AppendGoalIteration(dataDir(), r.PathValue("workspace_id"), r.PathValue("goal_id"), body)
		reply(w, result, err, notFoundOrInvalid("Missing resource"))
	}
}

// goalStatusCall updates a goal's status. A `complete` that only rests on a skip
// reason leaves the goal blocked and unverified in the core (skip is not
// approve, WS-N27); completing a skipped goal needs `human_approved`, which is
// honoured only for an authenticated human approver. Open mode (no credentials)
// is one indistinguishable local identity, so it cannot record an approval: a
// skipped goal there stays blocked until real verification passes.
func goalStatusCall() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body workspaceops.GoalStatusUpdateRequest
		if !decodeJSONBody(w, r, &body) {
			return
		}
		if body.HumanApproved {
			// An approval completes a goal; it is not a way to set any other status.
			// Refusing a contradictory body keeps the approval's meaning exact.
			if strings.TrimSpace(body.Status) != workspaceops.GoalStatusComplete {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error":  "human_approved may only be sent with status \"complete\"",
					"reason": "human_approval_requires_complete",
				})
				return
			}
			p := principalFromContext(r.Context())
			if p == nil || !workspaceops.IsHumanApprover(p) || workspaceops.IsOpenModeIdentity(p.ID) {
				// A withheld approval is a denied transition, so it is audited like the
				// other human-approval refusals (WS-N27).
				actor := "anonymous"
				if p != nil {
					actor = p.ID
				}
				workspaceops.RecordAuthAudit(dataDir(), workspaceops.AuthAuditEvent{
					Action:     "denied",
					Actor:      actor,
					Path:       r.URL.Path,
					Method:     r.Method,
					RemoteAddr: r.RemoteAddr,
					Detail:     "goal approval refused: not an authenticated human approver (open mode cannot approve)",
				})
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error":  "human_approved needs an authenticated human approver's token (kind human, human-approver role); open mode cannot approve",
					"reason": "human_approver_required",
				})
				return
			}
			assurance := workspaceops.AssuranceAdvisory
			if p.PresenceOnly {
				// A presence-only token is refused as a bearer token above, so this
				// branch is unreachable over HTTP; kept so the label follows the token.
				assurance = workspaceops.AssuranceUserPresence
			}
			goal, err := workspaceops.ApproveGoal(dataDir(), r.PathValue("workspace_id"), r.PathValue("goal_id"),
				workspaceops.GoalApproval{
					Approver:  p.ID,
					Owner:     p.Owner,
					Assurance: assurance,
					Note:      strings.TrimSpace(body.ApprovalNote),
				}, strings.TrimSpace(body.ApprovalNote))
			if err == nil {
				// A recorded approval is itself an authorization event worth keeping.
				workspaceops.RecordAuthAudit(dataDir(), workspaceops.AuthAuditEvent{
					Action:     "approve",
					Actor:      p.ID,
					Role:       p.Role,
					Path:       r.URL.Path,
					Method:     r.Method,
					RemoteAddr: r.RemoteAddr,
					Detail:     "goal approval recorded",
				})
			}
			reply(w, goal, err, notFoundOrInvalid("Missing resource"))
			return
		}
		goal, err := workspaceops.UpdateGoalStatus(dataDir(), r.PathValue("workspace_id"), r.PathValue("goal_id"), body)
		reply(w, goal, err, notFoundOrInvalid("Missing resource"))
	}
}

// goalText answers one of a goal's text documents with its content type.
func goalText(op func(dataDir, workspaceID, goalID string) (string, error), contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		text, err := op(dataDir(), r.PathValue("workspace_id"), r.PathValue("goal_id"))
		if err != nil {
			notFoundResource(w, err)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(text))
	}
}
