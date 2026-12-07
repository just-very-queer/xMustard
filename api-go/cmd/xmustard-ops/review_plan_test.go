//go:build review

package main

import (
	"strings"
	"testing"
)

// review plan prints the sealed change, its deterministic chunks and a complete
// verdict when every chunk fits the default budget.
func TestReviewPlanPrintsTheChunks(t *testing.T) {
	dir, ws := anchorWorkspace(t)
	e, out, errOut := testEnv(nil, "")
	if code := runOps(e, "review", "plan", ws, "--base", "main", "--data-dir", dir); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	res := decodeOut(t, out)
	run := res["run"].(map[string]any)
	if run["verdict"] != "complete" || res["label"] == "" || res["change"].(map[string]any)["diff_sha256"] == "" {
		t.Fatalf("result = %v", res)
	}
	chunks := res["chunks"].([]any)
	if len(chunks) != 1 || chunks[0].(map[string]any)["id"] != "chunk-1" {
		t.Fatalf("chunks = %v", chunks)
	}
	if failed, ok := run["failed_chunks"]; ok && failed != nil && len(failed.([]any)) != 0 {
		t.Fatalf("failed = %v", failed)
	}
}

// review plan under a budget no single section fits reports the chunk cannot-fit,
// prints the plan, fails the run and exits non-zero.
func TestReviewPlanRefusesAChunkOverTheBudget(t *testing.T) {
	dir, ws := anchorWorkspace(t)
	e, out, _ := testEnv(nil, "")
	if code := runOps(e, "review", "plan", ws, "--base", "main", "--data-dir", dir, "--chunk-bytes", "1", "--chunk-lines", "1"); code != exitError {
		t.Fatalf("exit %d, want %d", code, exitError)
	}
	res := decodeOut(t, out)
	run := res["run"].(map[string]any)
	if run["verdict"] != "failed" {
		t.Fatalf("verdict = %v", run["verdict"])
	}
	failed := run["failed_chunks"].([]any)
	if len(failed) != 1 || failed[0].(map[string]any)["status"] != "cannot_fit" {
		t.Fatalf("failed = %v", failed)
	}
}

func TestReviewPlanUsage(t *testing.T) {
	for name, args := range map[string][]string{
		"no base":            {"review", "plan", "ws"},
		"a stray arg":        {"review", "plan", "ws", "--base", "main", "extra"},
		"a negative attempt": {"review", "plan", "ws", "--base", "main", "--attempts", "-1"},
		"a negative backoff": {"review", "plan", "ws", "--base", "main", "--backoff-ms", "-1"},
	} {
		e, _, _ := testEnv(nil, "")
		if code := runOps(e, args...); code != exitUsage {
			t.Errorf("%s: exit %d, want %d", name, code, exitUsage)
		}
	}
	// A head already in the base has nothing to review: an error, not a clean plan.
	dir, ws := anchorWorkspace(t)
	e, _, errOut := testEnv(nil, "")
	if code := runOps(e, "review", "plan", ws, "--base", "feature", "--head", "HEAD", "--data-dir", dir); code != exitError ||
		!strings.Contains(errOut.String(), "already in") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}
