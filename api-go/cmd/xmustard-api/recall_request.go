package main

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"xmustard/api-go/internal/workspaceops"
)

// recallRequest reads a ranked recall from GET context/active (WS-20). Lists are
// comma-separated; booleans are "true"; max_chars out of range is rejected by
// RecallWith, never clamped. The caller is the authenticated principal, never an
// argument. q is the query the route already parsed, so a `filter=` pair the strict
// parser refused never reaches here as an absent filter (recallQuery).
func recallRequest(q url.Values, caller string) (workspaceops.RecallRequest, error) {
	req := workspaceops.RecallRequest{
		Query: q.Get("query"), Paths: csvList(q, "paths"), Kinds: csvList(q, "kind"), Tags: csvList(q, "tags"),
		Topic: q.Get("topic"), PathPrefix: q.Get("path_prefix"), Since: q.Get("since"), Until: q.Get("until"),
		By: q.Get("by"), Status: q.Get("status"), Cursor: q.Get("cursor"), Render: q.Get("render"),
		SessionID: q.Get("session_id"), Tier: q.Get("tier"), Subject: q.Get("subject"), Predicate: q.Get("predicate"),
		AsOf: q.Get("as_of"), Seed: q.Get("seed"),
		// The reader's own narrowing keys (WS-29b): a dir, run or session scoped
		// memory is served only inside the key the read names. The MCP recall tool
		// carries none of them because tools/list has no byte headroom for a ninth
		// argument (5.1 rule 9); path_prefix is deliberately NOT reused as the
		// directory key, because it filters by declared path anchors and a
		// dir-scoped memory need not declare one.
		Dir: q.Get("dir"), RunID: q.Get("run_id"),
		// include_shared makes this a cross-workspace read (WS-30e): the caller's own
		// global memories stored under another workspace join the ranking when a live
		// grant names them and their applicability HERE is verified_here on the served
		// revision. Like the scope keys it is HTTP-only, and no argument names a source
		// workspace: only a grant can widen the read.
		IncludeShared: q.Get("include_shared") == "true",
		// Typed filters (WS-N9): repeatable `filter=field:operator:value[,value...]`.
		// Parsed and validated by RecallWith before any storage work, so an unsupported
		// field or operator is a 400, never an unfiltered answer. Over MCP the recall tool
		// exposes this as its Advanced `filter` argument, sent as one repeated filter= per
		// filter (';'-separated at the tool, so each keeps its own comma list).
		Filter: q["filter"],
		Caller: caller,
	}
	for name, dst := range map[string]*bool{
		"explain": &req.Explain, "names_only": &req.NamesOnly, "include_pending": &req.IncludePending,
		"include_superseded": &req.IncludeSuperseded, "show_expired": &req.ShowExpired, "include_merged": &req.IncludeMerged,
		"valid_only": &req.ValidOnly,
	} {
		*dst = q.Get(name) == "true"
	}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			req.Limit = min(n, maxRecallLimit) // clamp: recall stays bounded
		}
	}
	if v := q.Get("max_chars"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return req, fmt.Errorf("max_chars %q is not an integer: %w", v, workspaceops.ErrInvalidInput)
		}
		req.MaxChars = n
	}
	return req, nil
}

func csvList(q url.Values, name string) []string {
	var out []string
	for _, v := range q[name] {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}
