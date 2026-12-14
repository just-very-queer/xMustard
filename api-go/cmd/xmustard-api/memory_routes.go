package main

import (
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	"xmustard/api-go/internal/budget"
	"xmustard/api-go/internal/workspaceops"
)

// registerMemoryRoutes mounts the governed-memory writes: remember (propose, supersede,
// edit, retire, restore), verify, the legacy in-place edit and the approver's
// retract/purge/restore. Every write is attributed to the authenticated principal, never to a
// caller-asserted name; open-mode callers collapse to one identity.
func registerMemoryRoutes(mux routeRegistrar) {
	mux.HandleFunc("POST /api/workspaces/{workspace_id}/context", func(w http.ResponseWriter, r *http.Request) {
		caller, ok := requireMemoryCaller(w, r, workspaceops.RoleProposer)
		if !ok {
			return
		}
		var req workspaceops.RememberRequest
		// body optional (query params are the MCP-bridge path), but never malformed
		if !requireWellFormedJSON(w, r, &req) {
			return
		}
		q := r.URL.Query()
		for _, f := range []struct {
			dst *string
			key string
		}{{&req.Content, "content"}, {&req.Title, "title"}, {&req.Permission, "permission"}} {
			if *f.dst == "" {
				*f.dst = q.Get(f.key)
			}
		}
		if len(req.Paths) == 0 && q.Get("paths") != "" {
			req.Paths = strings.Split(q.Get("paths"), ",")
		}
		// a handoff capsule is session evidence, not memory (WS-33): schema-checked and
		// stored in the session ledger, never proposed or verified
		if strings.EqualFold(strings.TrimSpace(req.Kind), workspaceops.LedgerHandoff) {
			result, err := workspaceops.RememberHandoff(dataDirOf(r), r.PathValue("workspace_id"), req, req.SessionID, caller.actor())
			respondMemoryWrite(w, r, caller, result, err)
			return
		}
		// op=job answers one consolidation job (WS-32a, PAR-GOV-13): the agent claims it under
		// the store's compare-and-set lease and its answer is a proposal, like any other. It is
		// routed before the human hold because a job's answer is ordinary proposal work, not a
		// confirmation, and because the claim must not be held open waiting for a human.
		if strings.EqualFold(strings.TrimSpace(req.Op), workspaceops.RememberOpJob) {
			outcome, err := workspaceops.AnswerJob(r.Context(), dataDirOf(r), r.PathValue("workspace_id"),
				workspaceops.JobRequest{JobID: req.JobID, Actor: caller.actor(), Decision: req.Decision,
					Proposal: &req, Skip: strings.TrimSpace(req.Title) == "" && strings.TrimSpace(req.Content) == ""})
			respondMemoryWrite(w, r, caller, outcome, err)
			return
		}
		if _, ok := holdForHuman(w, r, caller, func() (workspaceops.HumanConfirmation, error) {
			return workspaceops.DescribeRemember(dataDirOf(r), r.PathValue("workspace_id"), req)
		}); !ok {
			return
		}
		result, err := workspaceops.RememberWithContext(r.Context(), dataDirOf(r), r.PathValue("workspace_id"), req, caller.actor())
		respondMemoryWrite(w, r, caller, result, err)
	})
	mux.HandleFunc("POST /api/workspaces/{workspace_id}/context/{entry_id}/verify", func(w http.ResponseWriter, r *http.Request) {
		caller, ok := requireMemoryCaller(w, r, workspaceops.RoleVerifier)
		if !ok {
			return
		}
		var req struct {
			Approve        bool   `json:"approve"`
			Outcome        string `json:"outcome"`
			Revision       int64  `json:"revision"`
			Note           string `json:"note"`
			Target         string `json:"target"`
			EvidenceHandle string `json:"evidence_handle"`
		}
		// body optional (query params are the MCP-bridge path), but never malformed
		if !requireWellFormedJSON(w, r, &req) {
			return
		}
		q := r.URL.Query()
		if q.Has("approve") {
			req.Approve = q.Get("approve") == "true" // only a literal "true" approves; anything else is a reject
		}
		if req.Note == "" {
			req.Note = q.Get("note")
		}
		if req.Outcome == "" {
			req.Outcome = q.Get("outcome")
		}
		if req.Revision == 0 && q.Has("revision") {
			n, err := strconv.ParseInt(q.Get("revision"), 10, 64)
			if err != nil || n < 1 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "revision must be a positive integer"})
				return
			}
			req.Revision = n
		}
		if req.Outcome == "" && !req.Approve {
			req.Outcome = workspaceops.OutcomeReject
		}
		verify := workspaceops.VerifyRequest{Outcome: req.Outcome, Revision: req.Revision, Note: req.Note,
			Target: req.Target, EvidenceHandle: req.EvidenceHandle}
		confirmed, ok := holdForHuman(w, r, caller, func() (workspaceops.HumanConfirmation, error) {
			return workspaceops.DescribeVerify(dataDirOf(r), r.PathValue("workspace_id"), r.PathValue("entry_id"), verify)
		})
		if !ok {
			return
		}
		if confirmed != nil && confirmed.Revision > 0 {
			verify.Revision = confirmed.Revision // the revision the human was shown
		}
		// The verifier is the AUTHENTICATED principal; a body "agent" is ignored. In
		// open mode all unauthenticated callers collapse to a single identity, so N
		// fabricated agent names cannot satisfy the multi-agent gate.
		result, err := workspaceops.VerifyContextOutcome(dataDirOf(r), r.PathValue("workspace_id"), r.PathValue("entry_id"),
			caller.actor(), verify)
		respondMemoryWrite(w, r, caller, result, err)
	})
	mux.HandleFunc("PUT /api/workspaces/{workspace_id}/context/{entry_id}", func(w http.ResponseWriter, r *http.Request) {
		// The legacy in-place edit, bound to the entry's author (or an admin): it serves
		// the new content at once and resets verification, so an unbound edit would let
		// any caller rewrite and demote any readwrite memory. remember(op=edit) is the
		// governed focused edit.
		caller, ok := requireMemoryCaller(w, r, workspaceops.RoleProposer)
		if !ok {
			return
		}
		var req struct {
			Content string `json:"content"`
		}
		// Same strict body handling as propose/verify, but required: 400 on an absent,
		// malformed or trailing-junk body, 413 past the cap. Empty content is a 400
		// from UpdateContextContent, so a misspelled field cannot blank a memory.
		if !requireJSONBody(w, r, &req) {
			return
		}
		result, err := workspaceops.UpdateContextContent(dataDirOf(r), r.PathValue("workspace_id"), r.PathValue("entry_id"), req.Content, caller.actor())
		respondMemoryWrite(w, r, caller, result, err)
	})
	// The approver's lifecycle routes, not MCP tools: DELETE retracts at once, or with
	// purge=true deletes the entry's text (secrets, PII) and keeps a digest tombstone;
	// restore brings a retired, retracted, superseded or expired entry back.
	mux.HandleFunc("DELETE /api/workspaces/{workspace_id}/context/{entry_id}", func(w http.ResponseWriter, r *http.Request) {
		remove := workspaceops.RetractContext
		if r.URL.Query().Get("purge") == "true" {
			remove = workspaceops.PurgeContext
		}
		approverLifecycleWrite(w, r, remove)
	})
	mux.HandleFunc("POST /api/workspaces/{workspace_id}/context/{entry_id}/restore", func(w http.ResponseWriter, r *http.Request) {
		approverLifecycleWrite(w, r, workspaceops.RestoreContext)
	})
	// The standing-memory projection (WS-31): the core tier the injection policy admits
	// and the deferred index, compiled from promoted state and cached by memory revision.
	// The MCP server puts its text in initialize.instructions; clients that drop the
	// instructions read it as xmustard://memory/core or through the orient prompt.
	mux.HandleFunc("GET /api/workspaces/{workspace_id}/memory/core", func(w http.ResponseWriter, r *http.Request) {
		budget := 0
		if v := r.URL.Query().Get("max_chars"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "max_chars must be an integer", "argument": "max_chars"})
				return
			}
			budget = n
		}
		p, err := workspaceops.CoreProjection(r.Context(), dataDirOf(r), r.PathValue("workspace_id"), budget)
		if err != nil {
			respondError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, p)
	})
	// Cross-workspace sharing (WS-30e, PAR-SHARE-02): the operator's side of a shared
	// read. It records one memory's standing in a target workspace and, on request, the
	// grant that lets the caller's global memory cross there. The source is the memory's
	// OWN workspace, never a request field, so a share cannot move a memory between
	// stores. The path workspace is the TARGET; the memory is found by id in the one
	// store this data dir holds, and a memory already in the target is refused.
	mux.HandleFunc("POST /api/workspaces/{workspace_id}/context/shares", func(w http.ResponseWriter, r *http.Request) {
		caller, ok := requireMemoryCaller(w, r, workspaceops.RoleAdmin)
		if !ok {
			return
		}
		var req workspaceops.ShareRequest
		if !requireWellFormedJSON(w, r, &req) {
			return
		}
		req.TargetWorkspace = r.PathValue("workspace_id")
		result, err := workspaceops.ShareMemory(r.Context(), dataDirOf(r), req, caller.actor())
		respondMemoryWrite(w, r, caller, result, err)
	})
}

// approverLifecycleWrite runs one reasoned lifecycle change as an admin or human
// approver. The reason comes from the body or the query.
func approverLifecycleWrite(w http.ResponseWriter, r *http.Request,
	change func(dataDir, workspaceID, entryID, reason string, actor workspaceops.ContextActor) (*workspaceops.ContextEntry, error)) {
	caller, ok := requireMemoryCaller(w, r, workspaceops.RoleHumanApprover)
	if !ok {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if !requireWellFormedJSON(w, r, &req) {
		return
	}
	if req.Reason == "" {
		req.Reason = r.URL.Query().Get("reason")
	}
	result, err := change(dataDirOf(r), r.PathValue("workspace_id"), r.PathValue("entry_id"), req.Reason, caller.actor())
	respondMemoryWrite(w, r, caller, result, err)
}

// memoryAuthorityErrors are the refusals of a memory write that answer 403 and are
// audited: the caller is authenticated but lacks authority over this entry.
var memoryAuthorityErrors = []error{workspaceops.ErrNotEntryAuthor, workspaceops.ErrApproverRequired,
	workspaceops.ErrVerifierRequired, workspaceops.ErrSameOwner, workspaceops.ErrDelegatedSelfVerify}

// respondMemoryWrite answers a governed-memory write. A write the memory policy refuses
// answers its violations ({field, rule, limit, actual}): 403, audited, when only a human
// approver could make it (protected fields and patterns), 400 otherwise.
func respondMemoryWrite(w http.ResponseWriter, r *http.Request, caller memoryCaller, result any, err error) {
	var pv *workspaceops.MemoryPolicyError
	if errors.As(err, &pv) {
		status := http.StatusBadRequest
		if pv.NeedsHumanApprover() {
			status = http.StatusForbidden
			workspaceops.RecordAuthAudit(dataDirOf(r), workspaceops.AuthAuditEvent{
				Action: "denied", Actor: caller.id(), Detail: err.Error(),
				Method: r.Method, Path: r.URL.Path, RemoteAddr: r.RemoteAddr,
			})
		}
		writeMutationRefusal(w, err, status, pv.Violations)
		return
	}
	for _, denied := range memoryAuthorityErrors {
		if errors.Is(err, denied) {
			workspaceops.RecordAuthAudit(dataDirOf(r), workspaceops.AuthAuditEvent{
				Action: "denied", Actor: caller.id(), Detail: err.Error(),
				Method: r.Method, Path: r.URL.Path, RemoteAddr: r.RemoteAddr,
			})
			writeMutationRefusal(w, err, http.StatusForbidden, nil)
			return
		}
	}
	if err != nil {
		respondMutationRefusal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// respondMutationRefusal answers a refused governed-memory write with its typed refusal
// beside the legacy error (WS-N23). The status is the error's own class (423 for a lock,
// 409 for a conflict and for a stale revision), and the refusal names the closed-union
// arm, a stable code and, for a stale revision, the current revision and digest to
// rebase on. A fault that is not a typed refusal keeps the plain error: no outcome is
// claimed for a server error.
func respondMutationRefusal(w http.ResponseWriter, r *http.Request, err error) {
	// Memory admission is not a governed-memory decision: a write refused because the
	// budget's heavy slot is held (a legacy import waiting on it, govstore's own
	// acquireImportSlot) re-answers the protocol-correct 503 the rest of the API does,
	// with Retry-After and "overloaded":true, which the MCP bridge turns back into a
	// retryable overload. It keeps that status here (WS-N23 changed no existing one).
	if errors.Is(err, budget.ErrOverloaded) {
		writeOverloaded(w)
		return
	}
	status := http.StatusInternalServerError
	if de, ok := workspaceops.AsDomainError(err); ok {
		status = httpStatusForClass(de.Class)
	} else if refusal, ok := workspaceops.MutationRefusalFor(err); ok {
		// A store error that reached here unwrapped (a *ConflictError from a caller that
		// did not go through mapStoreErr) still carries the class its arm implies, so a
		// stale revision is a 409 and a busy store a 423, never the 500 of an untyped
		// error. An internal fault classifies to no refusal, so it keeps its 500.
		status = httpStatusForClass(refusal.Class)
	}
	writeMutationRefusal(w, err, status, nil)
}

// writeMutationRefusal writes the error body for a governed-memory write refusal at
// status: the legacy error text, the policy violations when the refusal has them, and
// the typed refusal members when the error classifies.
func writeMutationRefusal(w http.ResponseWriter, err error, status int, violations any) {
	// A typed domain error discloses its public message and nothing else, exactly as
	// respondError did: an internal fault's cause is logged, never returned, and a
	// non-internal class keeps its Public text without the cause appended. A missing
	// target keeps the legacy "Missing resource" text.
	message := err.Error()
	if de, ok := workspaceops.AsDomainError(err); ok {
		if de.Class == workspaceops.ClassInternal {
			// The cause, not the public text: the public text is already "internal error",
			// and an operator reading the log wants the detail behind it.
			log.Printf("internal error: %v", errors.Unwrap(de)) // detail logged, not disclosed
			message = "internal error"
		} else {
			message = de.Public
		}
	} else if errors.Is(err, os.ErrNotExist) {
		message = "Missing resource"
	}
	body := map[string]any{"error": message}
	if violations != nil {
		body["violations"] = violations
	}
	if refusal, ok := workspaceops.MutationRefusalFor(err); ok {
		body["outcome"] = refusal.Outcome
		body["code"] = refusal.Code
		if refusal.Outcome == workspaceops.OutcomeStaleRevision {
			body["base_revision"], body["current_revision"] = refusal.BaseRevision, refusal.CurrentRevision
			body["head_revision"], body["current_digest"] = refusal.HeadRevision, refusal.CurrentDigest
		}
	}
	writeJSON(w, status, body)
}
