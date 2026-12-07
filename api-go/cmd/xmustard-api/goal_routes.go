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

// goalCallerOwner is the owner of the principal to stamp on a goal record. One
// person can hold several tokens, so self-approval compares owners as well as ids
// (WS-N27). It is never read from the request body either.
func goalCallerOwner(r *http.Request) string {
	if p := principalFromContext(r.Context()); p != nil && strings.TrimSpace(p.Owner) != "" {
		return p.Owner
	}
	return goalCallerID(r)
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
		body.CreatedByOwner = goalCallerOwner(r)
		result, err := workspaceops.CreateGoal(dataDirOf(r), r.PathValue("workspace_id"), body)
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
		body.AuthorOwner = goalCallerOwner(r)
		result, err := workspaceops.AppendGoalIteration(dataDirOf(r), r.PathValue("workspace_id"), r.PathValue("goal_id"), body)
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
				// other human-approval refusals (WS-N27). It has its own throttle bucket
				// beside "denied" (one event a second per audit file, the suppressed count
				// on the next), so a flood of other denials cannot mask it.
				actor := "anonymous"
				if p != nil {
					actor = p.ID
				}
				workspaceops.RecordAuthAudit(dataDirOf(r), workspaceops.AuthAuditEvent{
					Action:     workspaceops.AuthAuditApprovalDenied,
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
			// The core re-authenticates this same token against the data dir's token
			// store, so an approval is never a caller-asserted name. A caller whose
			// credential arrived only in the context (an in-process test) still needs
			// a token for the core to check; without one the approval is refused.
			token := bearerTokenFromContext(r.Context())
			goal, err := workspaceops.ApproveGoal(dataDirOf(r), r.PathValue("workspace_id"), r.PathValue("goal_id"),
				token, workspaceops.TokenBearer, strings.TrimSpace(body.ApprovalNote))
			if err == nil {
				// A recorded approval is itself an authorization event worth keeping.
				workspaceops.RecordAuthAudit(dataDirOf(r), workspaceops.AuthAuditEvent{
					Action:     "approve",
					Actor:      p.ID,
					Role:       p.Role,
					Path:       r.URL.Path,
					Method:     r.Method,
					RemoteAddr: r.RemoteAddr,
					Detail:     "goal approval recorded",
				})
			} else {
				// A refused approval is a denied transition too, whether the refusal is
				// self-approval, a red suite or an unknown goal (WS-N27). Its own action has
				// its own throttle bucket, so a denial in the same second does not suppress
				// it.
				workspaceops.RecordAuthAudit(dataDirOf(r), workspaceops.AuthAuditEvent{
					Action:     workspaceops.AuthAuditApprovalDenied,
					Actor:      p.ID,
					Role:       p.Role,
					Path:       r.URL.Path,
					Method:     r.Method,
					RemoteAddr: r.RemoteAddr,
					Detail:     "goal approval refused: " + err.Error(),
				})
			}
			reply(w, goal, err, notFoundOrInvalid("Missing resource"))
			return
		}
		// A plain status change (not an approval) still needs the proposer role: the
		// widened route gate admits a human-approver token so it can approve, not so
		// it can move a goal's status arbitrarily.
		if !requireRole(w, r, workspaceops.RoleProposer) {
			return
		}
		goal, err := workspaceops.UpdateGoalStatus(dataDirOf(r), r.PathValue("workspace_id"), r.PathValue("goal_id"), body)
		// A refused `complete` is answered 200 with the goal still blocked and
		// unverified; the body carries `withheld: true`, and a client that only checks
		// the status code must not read it as complete (WS-N27). The core leaves the
		// goal's status alone for a draft or archived goal it refuses to complete.
		reply(w, goal, err, notFoundOrInvalid("Missing resource"))
	}
}

// goalText answers one of a goal's text documents with its content type.
func goalText(op func(dataDir, workspaceID, goalID string) (string, error), contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		text, err := op(dataDirOf(r), r.PathValue("workspace_id"), r.PathValue("goal_id"))
		if err != nil {
			notFoundResource(w, err)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(text))
	}
}
