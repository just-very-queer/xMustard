package govstore

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// The store writers that run outside the governance write fence (WS-N6) must never
// change a row a fenced writer reads for its compare-and-set: an existing entry's row,
// that entry's revision rows (state and digest, and the content of the served, head and
// pending ones), their votes, and the lease. Each writer below runs against a store that
// holds served, superseded and pending revisions with votes, and the test pins two
// things: the set of tables it may change at all, and that the fenced rows of every entry
// that existed before it are exactly as they were. A writer that starts touching another
// table, or a fenced row, fails here before it can race a fenced write unnoticed
// (workspaceops.governanceUpdate states the same list).
func TestUnfencedWritersLeaveTheFencedRowsAlone(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	s := openTestStore(t, clk)
	agent := Actor{Principal: "agent-1", SessionID: "sess-1"}

	// r1: revision 1 approved and then replaced by an activated revision 2, so retention
	// has an accepted revision that is no longer served, whose content it may drop.
	propose(t, s, "r1", "t", "version one", "a.go")
	vote(t, s, "r1", bob, VerdictApprove)
	// r2: a pending revision 2 with a vote on it, which retention must never drop.
	propose(t, s, "r2", "t", "served text")
	mustUpdate(t, s, func(tx Tx) error {
		if _, err := tx.AppendRevision(ctx, RevisionInput{EntryID: "r1", BaseRevision: 1, Op: "edit",
			Content: "version two", Activate: true}, alice); err != nil {
			return err
		}
		if _, err := tx.AppendRevision(ctx, RevisionInput{EntryID: "r2", BaseRevision: 1, Op: "edit",
			Content: "pending text"}, alice); err != nil {
			return err
		}
		if _, err := tx.RecordVote(ctx, VoteInput{EntryID: "r2", Revision: 2, Verdict: VerdictApprove}, bob); err != nil {
			return err
		}
		if _, err := tx.UpsertSession(ctx, SessionInput{ID: "sess-1", WorkspaceID: "ws1"}, agent); err != nil {
			return err
		}
		for i := range 5 {
			if _, err := tx.AppendSessionEvent(ctx, SessionEventInput{SessionID: "sess-1", Kind: "prompt",
				Body: fmt.Sprintf("prompt %d", i)}, agent); err != nil {
				return err
			}
		}
		if _, err := tx.RecordDeliveries(ctx, []DeliveryInput{{EntryID: "r1", Surface: "ground"}}, agent); err != nil {
			return err
		}
		return tx.PutEvidenceMeta(ctx, EvidenceMeta{Handle: "xm1.old", WorkspaceID: "ws1", Tool: "search",
			CapturedAt: canonTime(clk.Now()), ExpiresAt: canonTime(clk.Now().Add(time.Hour)), RawSHA256: Digest("x"), RawBytes: 1})
	})
	if _, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 401, 1, alive)); err != nil {
		t.Fatal(err)
	}

	legacyEntries := `[
	  {"id": "r1", "title": "t", "content": "a different text", "source": "alice", "permission": "readonly",
	   "status": "pending", "promoted": false, "required_verifications": 2,
	   "verifications": [{"agent": "carol", "approve": true, "at": "2026-01-01T00:00:00Z"}],
	   "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z"},
	  {"id": "legacy_new", "title": "t", "content": "imported text", "source": "alice", "permission": "readonly",
	   "status": "pending", "promoted": false, "required_verifications": 2, "paths": ["b.go"],
	   "verifications": [{"agent": "carol", "approve": true, "at": "2026-01-01T00:00:00Z"}],
	   "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z"}
	]`
	writers := []struct {
		name   string
		tables []string // the tables it may change; the FTS indexes are derived and not listed
		run    func() error
	}{
		{"session ledger append (the recall observability row among them)", []string{"sessions", "session_events"}, func() error {
			return s.Update(ctx, func(tx Tx) error {
				if _, err := tx.UpsertSession(ctx, SessionInput{ID: "sess-1", WorkspaceID: "ws1"}, agent); err != nil {
					return err
				}
				_, err := tx.AppendSessionEvent(ctx, SessionEventInput{SessionID: "sess-1", Kind: "prompt", Tool: "recall",
					Body: "recall row"}, agent)
				return err
			})
		}},
		{"session ledger trim (trimLedger)", []string{"session_events"}, func() error {
			return s.Update(ctx, func(tx Tx) error {
				n, err := tx.TrimSessionEvents(ctx, "sess-1", nil, 2)
				if err == nil && n == 0 {
					err = fmt.Errorf("the trim removed nothing")
				}
				return err
			})
		}},
		{"share (ShareMemory, POST /context/shares)", []string{"grants", "applicability", "events"}, func() error {
			return s.Update(ctx, func(tx Tx) error {
				if _, err := tx.Grant(ctx, GrantInput{SourceWorkspace: "ws1", TargetWorkspace: "ws2",
					Permission: PermissionRead}, alice); err != nil {
					return err
				}
				_, err := tx.SetApplicability(ctx, "r1", "ws2", ApplicabilityVerifiedHere, alice)
				return err
			})
		}},
		{"legacy feedback import", []string{"path_feedback"}, func() error {
			_, err := s.ImportFeedbackJSON(ctx, "ws1", strings.NewReader(`[{"path": "a.go", "retrieval_count": 4}]`))
			return err
		}},
		{"legacy entries import", []string{"entries", "revisions", "votes", "anchors", "dedupe_keys", "events"}, func() error {
			rep, err := s.ImportContextEntriesJSON(ctx, "ws1", strings.NewReader(legacyEntries), ImportOptions{Inline: true})
			if err == nil && (rep.Imported != 1 || rep.ConflictCount != 1) {
				err = fmt.Errorf("import report = %+v, want the new id imported and r1 left as a conflict", rep)
			}
			return err
		}},
		{"retention", []string{"session_events", "sessions", "deliveries", "evidence_meta", "jobs", "run_outcomes",
			"revisions"}, func() error {
			clk.Advance(400 * 24 * time.Hour)
			p := DefaultRetentionPolicy()
			p.RevisionContent = 180 * 24 * time.Hour
			rep, err := s.ApplyRetention(ctx, p)
			if err == nil && rep.RevisionContent != 1 {
				err = fmt.Errorf("retention report = %+v, want r1's superseded revision content dropped", rep)
			}
			return err
		}},
	}
	for _, w := range writers {
		ids := storeEntryIDs(t, s)
		beforeRows := fencedRows(t, s, ids)
		before := tableDumps(t, s)
		if err := w.run(); err != nil {
			t.Fatalf("%s: %v", w.name, err)
		}
		after := tableDumps(t, s)
		var changed []string
		for name, dump := range after {
			if before[name] != dump {
				changed = append(changed, name)
			}
		}
		slices.Sort(changed)
		if len(changed) == 0 {
			t.Fatalf("%s changed no table: the case proves nothing", w.name)
		}
		for _, name := range changed {
			if !slices.Contains(w.tables, name) {
				t.Errorf("%s changed table %s, outside its pinned set %v", w.name, name, w.tables)
			}
		}
		if got := fencedRows(t, s, ids); got != beforeRows {
			t.Errorf("%s changed a row a fenced writer reads:\nbefore:\n%s\nafter:\n%s", w.name, beforeRows, got)
		}
	}
}

// storeEntryIDs lists the open store's entry ids.
func storeEntryIDs(t *testing.T, s *SQLStore) []string {
	t.Helper()
	rows, err := s.readers.Query("SELECT id FROM entries ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// fencedRows renders the rows a fenced writer reads for its compare-and-set, for the
// given entries: the entry rows, their revision rows with the content of the served,
// head and pending revisions (the others' content is not read, and retention may drop
// it), their votes, and the lease rows.
func fencedRows(t *testing.T, s *SQLStore, ids []string) string {
	t.Helper()
	in := "'" + strings.Join(ids, "','") + "'"
	return strings.Join([]string{
		dumpQuery(t, s, "SELECT * FROM entries WHERE id IN ("+in+")"),
		dumpQuery(t, s, `SELECT r.pk, r.entry_id, r.revision, r.base_revision, r.state, r.op, r.title, r.description,
			r.content_digest, r.content_bytes, r.reason, r.author, r.author_key, r.session_id, r.head_sha, r.created_at,
			r.decided_at, CASE WHEN r.revision IN (e.revision, e.head_revision) OR r.state = 'pending' THEN r.content END
			FROM revisions r JOIN entries e ON e.id = r.entry_id WHERE r.entry_id IN (`+in+")"),
		dumpQuery(t, s, "SELECT * FROM votes WHERE entry_id IN ("+in+")"),
		dumpQuery(t, s, "SELECT * FROM write_leases"),
	}, "\n")
}

// tableDumps renders every ordinary table of the store, keyed by name. The FTS indexes
// and their shadow tables are left out: they are derived from the tables listed, and no
// fenced writer decides on them.
func tableDumps(t *testing.T, s *SQLStore) map[string]string {
	t.Helper()
	rows, err := s.readers.Query(`SELECT name FROM sqlite_master WHERE type = 'table'
		AND name NOT LIKE 'sqlite_%' AND name NOT LIKE '%fts%'`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string, len(names))
	for _, n := range names {
		out[n] = dumpQuery(t, s, "SELECT * FROM "+n)
	}
	if _, ok := out["entries"]; !ok {
		t.Fatalf("table listing found %v", names)
	}
	return out
}

// dumpQuery renders a query's rows as sorted lines, so the comparison does not depend on
// the order SQLite returns them in.
func dumpQuery(t *testing.T, s *SQLStore, query string) string {
	t.Helper()
	rows, err := s.readers.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			parts[i] = fmt.Sprintf("%s=%#v", cols[i], v)
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}
