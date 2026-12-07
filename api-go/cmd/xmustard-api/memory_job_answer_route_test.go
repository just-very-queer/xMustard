package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"xmustard/api-go/internal/govstore"
	"xmustard/api-go/internal/workspaceops"
)

// queueOneJob seeds a workspace with two memories sharing an anchor (which makes a
// dedupe cluster candidate), runs one consolidation pass, and returns the first job it
// queued. The pass is the operator's, so it writes only jobs and the watermark.
func queueOneJob(t *testing.T, dir, ws string, count int) govstore.Job {
	t.Helper()
	for i := 0; i < count; i++ {
		if _, err := workspaceops.ProposeContext(dir, ws, workspaceops.ProposeContextRequest{
			Title: fmt.Sprintf("fact %d", i), Content: fmt.Sprintf("thing %d about the parser", i),
			Paths: []string{"src/shared.go"}}); err != nil {
			t.Fatalf("seed memory %d: %v", i, err)
		}
	}
	pass, err := workspaceops.RunConsolidationPass(context.Background(), dir, ws,
		workspaceops.ConsolidationPassInput{Source: "entries", Actor: govstore.Actor{Principal: "worker-1"}})
	if err != nil {
		t.Fatalf("consolidation pass: %v", err)
	}
	if len(pass.Jobs) == 0 {
		t.Fatal("the pass queued nothing to answer")
	}
	return pass.Jobs[0]
}

// The HTTP route answers a consolidation job the way an agent does: POST remember with
// op=job and the proposal in the same body. The route hands the whole request to
// AnswerJob, and AnswerJob used to pass op "job" through to Remember, which has no such
// op, so every answer with a proposal failed after its job was claimed (WS-32a
// follow-up). The proposal must land, as a pending proposal, and the job must finish.
func TestRememberOpJobOverHTTPProposes(t *testing.T) {
	srv, dir := newRouteServer(t)
	ws := "wsJobAnswer"
	base := srv.URL + "/api/workspaces/" + ws
	tok := map[string]string{}
	for id, role := range map[string]string{"alice": "agent", "bob": "agent"} {
		raw, err := workspaceops.MintToken(dir, id, role)
		if err != nil {
			t.Fatal(err)
		}
		tok[id] = raw
	}
	job := queueOneJob(t, dir, ws, 2)

	body := fmt.Sprintf(`{"op":"job","job_id":%q,"decision":"these two restate each other; keeping one",`+
		`"title":"the parser caches tokens","content":"the parser caches tokenized results",`+
		`"supersedes":[%q]}`, job.ID, job.CandidateIDs[0])
	code, out := sendJSON(t, http.MethodPost, base+"/context", tok["alice"], body)
	if code != http.StatusOK {
		t.Fatalf("answer the job: %d %v", code, out)
	}
	proposed, _ := out["proposed"].(map[string]any)
	if proposed == nil || proposed["id"] == nil {
		t.Fatalf("the answer created no proposal: %v", out)
	}
	if proposed["promoted"] == true {
		t.Fatalf("the agent's own answer was promoted: %v", proposed)
	}
	if out["state"] != govstore.JobDone {
		t.Fatalf("the job is %v after the answer, want %s", out["state"], govstore.JobDone)
	}
	if out["requires_verification"] != true {
		t.Fatalf("the answer does not say the proposal needs a verifier: %v", out)
	}
	// The proposal is a real entry in the workspace's memory store, not a job result.
	got, err := workspaceops.ListContextEntries(dir, ws, "")
	if err != nil {
		t.Fatalf("list entries: %v", err)
	}
	var found bool
	for _, e := range got {
		if e.ID == proposed["id"] && e.Content == "the parser caches tokenized results" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the proposed entry is not in the store: %v", got)
	}
	// The job is now done and takes no second answer.
	code, again := sendJSON(t, http.MethodPost, base+"/context", tok["bob"], body)
	if code == http.StatusOK {
		t.Fatalf("a done job took a second answer: %v", again)
	}
}

// The MCP remember tool answers a job through the same route: its Build output carries
// op=job, job_id and decision to POST /context, with the proposal's title, content and
// supersedes beside them. This drives the full MCP path (initialize, then tools/call) so
// the tool's own Build and the route's answer path are exercised together, and asserts
// the proposal lands rather than the answer being refused after the job is claimed.
func TestMCPRememberToolAnswersAJob(t *testing.T) {
	srv, dir, tokens := mcpServer(t, exposurePosture{}, map[string]string{"alice": "agent"})
	c := &mcpHTTPClient{t: t, url: srv.URL + "/mcp?workspace=ws", token: tokens["alice"]}
	c.initialize()

	job := queueOneJob(t, dir, "ws", 2)
	res := c.call(2, "remember", map[string]any{"workspace_id": "ws", "op": "job", "job_id": job.ID,
		"decision": "these two restate each other; keeping one", "title": "the parser caches tokens",
		"content": "the parser caches tokenized results", "supersedes": job.CandidateIDs[0]})
	text := resultText(res)
	if res["isError"] == true {
		t.Fatalf("MCP remember(op=job): %s", text)
	}
	if !strings.Contains(text, `"state":"done"`) || !strings.Contains(text, `"proposed"`) {
		t.Fatalf("MCP remember(op=job) did not propose and finish the job: %s", text)
	}
}
