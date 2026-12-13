package workspaceops

import (
	"cmp"
	"context"
	"strings"

	"xmustard/api-go/internal/govstore"
)

// Recall observability (WS-N24; owner decision OQ-N24). Every recall a transport binds
// to an authenticated session appends one bounded ledger row (LedgerRecall) naming the
// entry ids it delivered and the ids it suppressed, each with an enumerated reason.
// The row is metadata only: no content, no query text, no excerpt. It keeps the same
// record and retention class as the other session rows ("session", 30 days), is
// written only after the final output selection and budgeting (so it describes what the
// caller actually got), is never written for a failed recall, and is not written at
// all without a session or in read-only mode (the caller attaches no ledger session).
//
// The reasons are closed and exact. A recall's suppressions are:
//
//   - already_shown: the session was already shown this entry, unchanged (seen-set).
//   - relevance:     an explicit query/path signal put the entry below the relevance
//                    gate, so it was never a candidate.
//   - budget:        the entry was selected, but max_chars left it out of the result.
//   - stale:         the entry's content or rank state moved between ranking and
//                    loading, so it was withheld rather than served at a stale label.
//
// Two reasons the parity report named are not written here because this implementation
// has no such suppression on recall: the echo discount (WS-N7) lowers a match's score
// but never drops it, and the injection policy withholds at the pushed surfaces
// (AdmitMemory: hook and core memory), not on a read. Scope is enforced inside the
// ranking's SQL before any row is read, so there is no id to record — and recording
// one would disclose exactly what the scope hides. The id lists are capped; every
// reason's total in Counts is complete regardless.
//
// The recall's session row is a ledger anchor, not a client session: it names the
// marker client recallLedgerClient, and every session list ground and the hooks read
// excludes that client in SQL (recallLedgerExcludeClients), so a recall over MCP never
// displaces a real session from `last_sessions`, `recent_sessions` or a handoff. Its
// rows keep the "session" retention class and start with the row that writes them.

// recallLedgerClient is the client name of a recall's session row. It is reserved: no
// adapter writes a session under it, so excluding it never hides a real session.
const recallLedgerClient = "recall"

// recallLedgerExcludeClients is the exclusion every session list passes, so a recall
// row's session never appears as a session to hand over or list.
var recallLedgerExcludeClients = []string{recallLedgerClient}

// recallEventMaxIDs caps how many entry ids one recall row lists per group. The counts
// stay complete; a capped id is counted in Omitted.
const recallEventMaxIDs = 64

// Recall suppression reasons, the closed set one suppressed id carries.
const (
	RecallSuppressedAlreadyShown = "already_shown"
	RecallSuppressedRelevance    = "relevance"
	RecallSuppressedBudget       = "budget"
	RecallSuppressedStale        = "stale"
)

// RecallSuppression is one entry a recall did not deliver, and why.
type RecallSuppression struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// RecallLedger is one recall's observability event: the delivered ids, the suppressed
// ids with their reason, and the complete per-reason counts.
type RecallLedger struct {
	Delivered  []string            `json:"delivered,omitempty"`
	Suppressed []RecallSuppression `json:"suppressed,omitempty"`
	// Counts holds every reason's total, complete even where an id list is capped.
	Counts map[string]int `json:"counts,omitempty"`
	// Omitted counts the ids a cap left out of Delivered and Suppressed together.
	Omitted int `json:"omitted,omitempty"`
	// Considered is how many entries of the page's window recall examined; Returned is
	// how many it delivered. The relevance gate runs over the whole ranking, so its
	// count is not bounded by Considered and is reported on a ranking's first page only.
	Considered int `json:"considered"`
	Returned   int `json:"returned"`
}

// note records one suppression, capped.
func (l *RecallLedger) note(id, reason string) {
	if l.Counts == nil {
		l.Counts = map[string]int{}
	}
	l.Counts[reason]++
	if len(l.Suppressed) >= recallEventMaxIDs {
		l.Omitted++
		return
	}
	l.Suppressed = append(l.Suppressed, RecallSuppression{ID: id, Reason: reason})
}

// deliver records one delivered id, capped.
func (l *RecallLedger) deliver(id string) {
	if len(l.Delivered) >= recallEventMaxIDs {
		l.Omitted++
		return
	}
	l.Delivered = append(l.Delivered, id)
}

// RecallLedgerSession is the session a recall's observability row is bound to: a
// transport session id is required, and a request without one records nothing (false).
// The key names the PRINCIPAL as well as the transport session, so a caller-supplied
// transport id can never address another principal's session row (AppendSessionEvent
// refuses one that is another principal's, and the row would be lost rather than
// disclosed — a lost audit row is still a loss). The session row's client is the
// reserved marker recallLedgerClient, which every session list excludes.
func RecallLedgerSession(transport, principal string) (LedgerSession, bool) {
	if strings.TrimSpace(transport) == "" {
		return LedgerSession{}, false
	}
	return LedgerSession{Client: recallLedgerClient, Session: keyPart(principal) + "." + keyPart(transport), Principal: principal}, true
}

// recordRecallEvent appends one recall's ledger row to the session the transport bound.
// It never fails the recall: a full queue drops the row and counts it, as every ledger
// write does. The row is written only after the result was built, so a failed recall
// (which returns before finishRecall) writes none.
func recordRecallEvent(dataDir string, sess LedgerSession, workspaceID string, ev RecallLedger) {
	sess.WorkspaceID = workspaceID
	RecordSession(dataDir, LedgerEvent{
		LedgerSession: sess, Kind: LedgerRecall, Tool: "recall", Recall: &ev,
	})
}

// RecallEventRow is one recall's observability row as an operator reads it back. The
// session's principal is the session row's, which already records it; this row carries
// the ids, reasons and counts alone.
type RecallEventRow struct {
	Session string        `json:"session"`
	Seq     int64         `json:"seq"`
	At      string        `json:"at"`
	Tool    string        `json:"tool,omitempty"`
	Recall  *RecallLedger `json:"recall"`
}

// RecallEvents reads back a workspace's recall observability rows, newest first: one
// session's when key names an execution key, else those of the workspace's most
// recently seen sessions. It is the operator's answer to "which ids did that recall
// deliver or suppress" without replaying the prompt; the rows are metadata, so they
// carry no content.
func RecallEvents(dataDir, workspaceID, key string, limit int) ([]RecallEventRow, error) {
	if err := validateSafeID("workspace", workspaceID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	var out []RecallEventRow
	err := memoryView(context.Background(), dataDir, workspaceID, func(r govstore.Reader) error {
		f := govstore.RecentEventFilter{WorkspaceID: workspaceID, Kinds: []string{LedgerRecall}, Limit: limit}
		if key = strings.TrimSpace(key); key != "" {
			s, err := workspaceSession(context.Background(), r, workspaceID, key)
			if err != nil {
				return err
			}
			f.SessionID = s.ID
		}
		rows, err := r.RecentSessionEvents(context.Background(), f)
		if err != nil {
			return err
		}
		// a workspace-wide read names its sessions by execution key, not by row id
		keys := map[string]string{}
		if f.SessionID == "" {
			sessions, err := r.ListSessions(context.Background(), govstore.SessionFilter{WorkspaceID: workspaceID,
				ExcludeRetention: RetentionTranscript, Limit: maxRecentSessions})
			if err != nil {
				return err
			}
			for _, s := range sessions {
				keys[s.ID] = s.ExecutionKey
			}
		}
		for _, row := range rows {
			d := rowText(row)
			if d.Recall == nil {
				continue
			}
			out = append(out, RecallEventRow{Session: cmp.Or(key, keys[row.SessionID]), Seq: row.Seq, At: row.At, Tool: row.Tool,
				Recall: d.Recall})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// maxRecentSessions bounds the sessions a workspace-wide RecallEvents read names.
const maxRecentSessions = 16
