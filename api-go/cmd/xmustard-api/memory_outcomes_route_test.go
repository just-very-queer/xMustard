package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"xmustard/api-go/internal/budget"
	"xmustard/api-go/internal/govstore"
	"xmustard/api-go/internal/workspaceops"
)

// A locked store answers 423, not the untyped 500 it used to fall through to (WS-N23).
// The class mapping is pinned here because it is the one new status the typed outcomes
// add: a conflict stays 409, a lock is 423.
func TestLockedClassMapsTo423(t *testing.T) {
	for class, want := range map[workspaceops.ErrorClass]int{
		workspaceops.ClassInternal:     http.StatusInternalServerError,
		workspaceops.ClassInvalidInput: http.StatusBadRequest,
		workspaceops.ClassNotFound:     http.StatusNotFound,
		workspaceops.ClassConflict:     http.StatusConflict,
		workspaceops.ClassUnavailable:  http.StatusServiceUnavailable,
		workspaceops.ClassForbidden:    http.StatusForbidden,
		workspaceops.ClassLocked:       http.StatusLocked,
	} {
		if got := httpStatusForClass(class); got != want {
			t.Errorf("httpStatusForClass(%v) = %d, want %d", class, got, want)
		}
	}
	if http.StatusLocked != 423 {
		t.Fatalf("http.StatusLocked = %d, want 423", http.StatusLocked)
	}
}

// A governed-memory write refused because the store is busy answers 423 with the locked
// outcome and a stable code, and the legacy error text is still there. The body is a
// refusal, not a claimed success: no result member is written with it.
//
// The error is the one mapStoreErr produces for a busy store, so removing its ErrBusy
// arm (and falling through to an untyped 500) fails this test, not only a helper-level
// case.
func TestBusyStoreRefusalIs423Locked(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/workspaces/ws/context", nil)
	busy := workspaceops.MapStoreError(fmt.Errorf("%w: database is locked", govstore.ErrBusy))
	if busy == nil || !errors.Is(busy, govstore.ErrBusy) {
		t.Fatalf("MapStoreError did not classify a busy store: %v", busy)
	}
	// The mapping must produce a typed lock, not merely an error that still matches
	// ErrBusy: with the ErrBusy arm gone the raw chain would match the sentinel and
	// MutationRefusalFor's own arm would still answer 423, so only the class pins the
	// mapper. Every route that goes through respondError (the session-ledger and
	// transcript writes) depends on this class, not on the memory refusal writer.
	de, ok := workspaceops.AsDomainError(busy)
	if !ok || de.Class != workspaceops.ClassLocked {
		t.Fatalf("MapStoreError(ErrBusy) is not a typed lock: %v", busy)
	}
	respondMemoryWrite(rec, req, memoryCaller{}, nil, busy)
	if rec.Code != http.StatusLocked {
		t.Fatalf("status = %d, want 423: %s", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["outcome"] != workspaceops.OutcomeLocked || body["code"] != workspaceops.OutcomeLocked {
		t.Fatalf("a lock names the locked arm and code: %v", body)
	}
	if body["error"] == "" || body["error"] == nil {
		t.Fatalf("the legacy error text must stay: %v", body)
	}
	if workspaceops.MutationOutcomeSucceeded(body["outcome"].(string)) {
		t.Fatalf("a locked result read as success: %v", body)
	}
}

// A route that answers through respondError (not the memory refusal writer) also gets
// the 423 for a busy store, because the class is in the shared store-error mapping.
func TestBusyStoreIs423OnRespondErrorRoutes(t *testing.T) {
	rec := httptest.NewRecorder()
	respondError(rec, workspaceops.MapStoreError(fmt.Errorf("%w: database is locked", govstore.ErrBusy)))
	if rec.Code != http.StatusLocked {
		t.Fatalf("respondError status = %d, want 423: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "governance store is held by another writer") {
		t.Fatalf("the lock's public text is missing: %s", rec.Body)
	}
}

// A memory admission refusal (the budget's heavy slot held by a legacy import) is not a
// governed-memory decision: it keeps the protocol-correct 503 + Retry-After +
// "overloaded":true that the MCP bridge turns back into a retryable overload, exactly as
// respondError answered it before WS-N23.
func TestOverloadRefusalKeeps503(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/workspaces/ws/context", nil)
	respondMemoryWrite(rec, req, memoryCaller{}, nil,
		fmt.Errorf("import legacy memory for workspace ws: %w", budget.ErrOverloaded))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["overloaded"] != true {
		t.Fatalf("an overload keeps \"overloaded\":true for the MCP bridge: %v", body)
	}
	if _, ok := body["outcome"]; ok {
		t.Fatalf("an admission refusal is not a governed-memory outcome: %v", body)
	}
}

// A stale revision is a 409 whose body carries the current revision, the head and the
// current digest to rebase on, as typed members rather than buried in prose (WS-N23).
func TestStaleRevisionRefusalCarriesTheDigest(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/workspaces/ws/context", nil)
	respondMemoryWrite(rec, req, memoryCaller{}, nil, &govstore.ConflictError{
		EntryID: "ctx_1", BaseRevision: 1, CurrentRevision: 2, CurrentDigest: strings.Repeat("ab", 32),
		HeadRevision: 3, Reason: "base revision is not the head",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["outcome"] != workspaceops.OutcomeStaleRevision {
		t.Fatalf("a stale revision names its arm: %v", body)
	}
	if body["current_revision"] != float64(2) || body["head_revision"] != float64(3) || body["base_revision"] != float64(1) {
		t.Fatalf("the revisions to rebase on: %v", body)
	}
	if body["current_digest"] != strings.Repeat("ab", 32) {
		t.Fatalf("the current digest to rebase on: %v", body)
	}
}

// A policy refusal keeps its structured violations and gains the refused arm, so a
// client that reads only the typed outcome learns the write was refused rather than
// inferring it from prose.
func TestPolicyRefusalKeepsViolationsAndNamesTheArm(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/workspaces/ws/context", nil)
	respondMemoryWrite(rec, req, memoryCaller{}, nil,
		&workspaceops.MemoryPolicyError{Violations: []workspaceops.MemoryPolicyViolation{
			{Field: "content", Rule: "max_chars", Limit: 256, Actual: 300},
		}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if vs, _ := body["violations"].([]any); len(vs) != 1 {
		t.Fatalf("violations lost: %v", body)
	}
	if body["outcome"] != workspaceops.OutcomeRefused || body["code"] != "policy" {
		t.Fatalf("policy refusal names the refused arm: %v", body)
	}
}

// An internal fault claims no outcome: the transport answers 500 with "internal error"
// and no union arm, because a fault is not a refusal a client can act on. The cause it
// wraps stays server-side, so "boom" must not appear in the body.
func TestInternalFaultCarriesNoOutcome(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/workspaces/ws/context", nil)
	fault := workspaceops.DomainError{Class: workspaceops.ClassInternal, Public: "internal error"}
	respondMemoryWrite(rec, req, memoryCaller{}, nil, fault.WithCause(errors.New("boom")))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["outcome"]; ok {
		t.Fatalf("an internal fault claimed a union outcome: %v", body)
	}
	if body["error"] != "internal error" || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("the fault's detail must stay server-side: %s", rec.Body)
	}
}

// End to end over the routes: a stale edit answers 409 with the typed refusal members,
// and a create answers 200 with outcome_v2 beside the legacy outcome.
func TestRouteAnswersTypedOutcomeAndStaleRefusal(t *testing.T) {
	srv, dir := newRouteServer(t)
	base := srv.URL + "/api/workspaces/wsOutcomes"
	raw, err := workspaceops.MintToken(dir, "alice", "agent")
	if err != nil {
		t.Fatal(err)
	}
	created, body := sendJSON(t, "POST", base+"/context", raw, `{"content":"a durable fact","permission":"readwrite"}`)
	if created != http.StatusOK {
		t.Fatalf("create: %d %v", created, body)
	}
	if body["outcome_v2"] != workspaceops.OutcomeCreated || body["outcome"] != workspaceops.OutcomeCreated {
		t.Fatalf("a create carries both the legacy and typed outcome: %v", body)
	}
	id := body["id"].(string)
	code, conflict := sendJSON(t, "POST", base+"/context", raw,
		`{"op":"edit","entry_id":"`+id+`","base_revision":9,"reason":"x","new_string":"y"}`)
	if code != http.StatusConflict {
		t.Fatalf("stale edit: %d %v", code, conflict)
	}
	if conflict["outcome"] != workspaceops.OutcomeStaleRevision || conflict["code"] != workspaceops.OutcomeStaleRevision {
		t.Fatalf("stale edit names its arm: %v", conflict)
	}
	if conflict["current_revision"] != float64(1) || conflict["current_digest"] == "" || conflict["current_digest"] == nil {
		t.Fatalf("stale edit carries the revision and digest to rebase on: %v", conflict)
	}
}

// End to end over the route: an idempotent remember repeat returns the first proposal
// with repeats=2 and writes no second entry (WS-N22).
func TestRouteIdempotentRememberFoldsARepeat(t *testing.T) {
	srv, dir := newRouteServer(t)
	base := srv.URL + "/api/workspaces/wsIdem"
	raw, err := workspaceops.MintToken(dir, "alice", "agent")
	if err != nil {
		t.Fatal(err)
	}
	body := `{"content":"The billing worker retries a failed charge three times.","permission":"readwrite","idempotent":true}`
	code, first := sendJSON(t, "POST", base+"/context", raw, body)
	if code != http.StatusOK {
		t.Fatalf("first idempotent proposal: %d %v", code, first)
	}
	if first["repeats"] != float64(1) || first["outcome"] != workspaceops.OutcomeCreated {
		t.Fatalf("a first idempotent proposal reports repeats 1: %v", first)
	}
	// The same content with different casing and spacing folds onto the first.
	code, second := sendJSON(t, "POST", base+"/context", raw,
		`{"content":"the BILLING worker retries a failed charge three times.","permission":"readwrite","idempotent":true}`)
	if code != http.StatusOK {
		t.Fatalf("repeat: %d %v", code, second)
	}
	if second["id"] != first["id"] || second["repeats"] != float64(2) {
		t.Fatalf("a repeat folds onto the first proposal with repeats 2: %v vs %v", second["id"], first["id"])
	}
	// Without the opt-in the next call is a new proposal again.
	code, third := sendJSON(t, "POST", base+"/context", raw,
		`{"content":"The billing worker retries a failed charge three times.","permission":"readwrite"}`)
	if code != http.StatusOK || third["id"] == first["id"] || third["repeats"] != nil {
		t.Fatalf("a non-idempotent call must be a new proposal with no repeats: %v", third)
	}
}
