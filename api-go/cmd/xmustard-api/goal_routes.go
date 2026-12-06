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
	{"POST /api/workspaces/{workspace_id}/goals", wsBodyCall(workspaceops.CreateGoal, notFoundOrInvalid("Workspace not found"))},
	{"GET /api/workspaces/{workspace_id}/goals/{goal_id}", itemCall("goal_id", workspaceops.GetGoal, notFoundResource)},
	{"PATCH /api/workspaces/{workspace_id}/goals/{goal_id}/status", goalStatusCall()},
	{"POST /api/workspaces/{workspace_id}/goals/{goal_id}/iterations", itemBodyCall("goal_id", workspaceops.AppendGoalIteration, notFoundOrInvalid("Missing resource"))},
	{"GET /api/workspaces/{workspace_id}/goals/{goal_id}/ledger", goalText(workspaceops.ReadGoalLedger, "text/markdown; charset=utf-8")},
	{"GET /api/workspaces/{workspace_id}/goals/{goal_id}/context", goalText(workspaceops.BuildGoalContextPacket, "text/plain; charset=utf-8")},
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
			p := principalFromContext(r.Context())
			if p == nil || !workspaceops.IsHumanApprover(p) || workspaceops.IsOpenModeIdentity(p.ID) {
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
