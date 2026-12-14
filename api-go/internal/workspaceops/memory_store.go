package workspaceops

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"xmustard/api-go/internal/govstore"
)

// Governed memory lives in one govstore SQLite database per data dir (PAR-STORE-01).
// The store is the single source of truth: every propose, vote, promotion, edit and
// baseline is one transaction there, with its event appended to the history, and it is
// safe across processes (the API daemon, a second API process, the ops CLI). The legacy
// per-workspace context_entries.json is imported once, on first access, and then moved
// aside as a backup; nothing writes it any more.
//
// Rollback: stop the API, run govstore's ExportContextEntriesJSON for each workspace
// (or restore workspaces/<ws>/context_entries.json from its .govstore-import.bak),
// and start the previous build. Entries changed after the cutover exist only in the
// store, so export rather than restore when the store has been written.

// memoryStoreFile is the governance database, relative to the data dir.
const memoryStoreFile = "governance.db"

func memoryStorePath(dataDir string) string { return filepath.Join(dataDir, memoryStoreFile) }

// maxIdleMemoryStores bounds how many stores stay open with no caller. A daemon serves
// one data dir; the bound matters for tests and tools that touch many.
const maxIdleMemoryStores = 2

type memoryStoreHandle struct {
	store *govstore.SQLStore
	refs  int
	used  time.Time
}

var memoryStores = struct {
	sync.Mutex
	open map[string]*memoryStoreHandle
	// faults holds the stores that failed an integrity check, by path.
	faults map[string]error
}{open: map[string]*memoryStoreHandle{}, faults: map[string]error{}}

// memoryStoreOptions lets a test observe the store it opens (the statement counter a
// bounded-query test asserts on). Production leaves it nil, so the store opens with its
// defaults; a test that sets it must restore nil when it is done.
var memoryStoreOptions func(path string) govstore.Options

// acquireMemoryStore returns the data dir's store and the function that hands it back.
func acquireMemoryStore(ctx context.Context, dataDir string) (*govstore.SQLStore, func(), error) {
	return acquireGovStore(ctx, dataDir, false)
}

// acquireGovStore is acquireMemoryStore; with check it also runs PRAGMA quick_check before
// handing the store out (at open on a short-lived connection, or on the open store). A
// store that failed its check is refused from then on (memory_store_health.go).
func acquireGovStore(ctx context.Context, dataDir string, check bool) (*govstore.SQLStore, func(), error) {
	path, err := filepath.Abs(memoryStorePath(dataDir))
	if err != nil {
		return nil, nil, err
	}
	memoryStores.Lock()
	defer memoryStores.Unlock()
	if err := memoryStores.faults[path]; err != nil {
		return nil, nil, err
	}
	h := memoryStores.open[path]
	if h == nil {
		opts := govstore.Options{QuickCheckOnOpen: check}
		if memoryStoreOptions != nil {
			opts = memoryStoreOptions(path)
			opts.QuickCheckOnOpen = check
		}
		s, err := govstore.Open(ctx, path, opts)
		if err != nil {
			return nil, nil, noteStoreFault(path, fmt.Errorf("open memory store: %w", err))
		}
		h = &memoryStoreHandle{store: s}
		memoryStores.open[path] = h
	} else if check {
		if err := h.store.QuickCheck(ctx); err != nil {
			return nil, nil, noteStoreFault(path, fmt.Errorf("check memory store: %w", err))
		}
	}
	h.refs++
	var once sync.Once
	return h.store, func() {
		once.Do(func() {
			memoryStores.Lock()
			defer memoryStores.Unlock()
			h.refs--
			h.used = time.Now()
			closeIdleMemoryStoresLocked(maxIdleMemoryStores)
		})
	}, nil
}

// closeIdleMemoryStoresLocked closes the least recently used idle stores until at most
// keep idle stores stay open. A store in use is never closed.
func closeIdleMemoryStoresLocked(keep int) {
	for {
		var oldest string
		idle := 0
		for p, h := range memoryStores.open {
			if h.refs > 0 {
				continue
			}
			idle++
			if oldest == "" || h.used.Before(memoryStores.open[oldest].used) {
				oldest = p
			}
		}
		if idle <= keep {
			return
		}
		_ = memoryStores.open[oldest].store.Close()
		delete(memoryStores.open, oldest)
	}
}

// CloseMemoryStores closes every idle governance store at shutdown, which runs after
// the HTTP server has drained its handlers. A store still held by a caller (a request
// that outlived the drain) is left open rather than closed under it: every committed
// transaction is already in the WAL, and SQLite replays the WAL on the next open, so
// skipping its checkpoint loses nothing.
func CloseMemoryStores() {
	memoryStores.Lock()
	defer memoryStores.Unlock()
	closeIdleMemoryStoresLocked(0)
}

// withMemoryStore runs fn against the data dir's store after the workspace's legacy
// JSON, if any, has been imported. The workspace id is checked first: it names the
// legacy file the import reads and renames, so it must not reach a path unvalidated.
func withMemoryStore(ctx context.Context, dataDir, workspaceID string, fn func(*govstore.SQLStore) error) error {
	if err := validateSafeID("workspace", workspaceID); err != nil {
		return err
	}
	s, release, err := acquireMemoryStore(ctx, dataDir)
	if err != nil {
		return err
	}
	defer release()
	if err := importLegacyContextEntries(ctx, s, dataDir, workspaceID); err != nil {
		return err
	}
	return mapStoreErr(fn(s))
}

// memoryUpdate runs fn in one store write transaction.
func memoryUpdate(ctx context.Context, dataDir, workspaceID string, fn func(govstore.Tx) error) error {
	return withMemoryStore(ctx, dataDir, workspaceID, func(s *govstore.SQLStore) error { return s.Update(ctx, fn) })
}

// memoryView runs fn against one read snapshot of the store.
func memoryView(ctx context.Context, dataDir, workspaceID string, fn func(govstore.Reader) error) error {
	return withMemoryStore(ctx, dataDir, workspaceID, func(s *govstore.SQLStore) error { return s.View(ctx, fn) })
}

// mapStoreErr turns store errors into the package's error classes, so HTTP and MCP keep
// answering 404 / 400 / 409 as they did for the JSON store.
func mapStoreErr(err error) error {
	return MapStoreError(err)
}

// MapStoreError is mapStoreErr, exported so a transport can classify a store failure it
// receives unwrapped, and so a route test can drive the same mapping a memory write goes
// through rather than rebuilding its result by hand (WS-N23). It is not a second mapper,
// and it is idempotent: a *DomainError that already came out of it (withMemoryStore maps
// once) is returned unchanged. Without that, a second pass re-matched the cause through
// Unwrap and rebuilt the message from err.Error() — Public plus ": " plus the cause — so
// a 409 carried its text doubled on the wire (finding on WS-N6, n6 round 3).
func MapStoreError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := AsDomainError(err); ok {
		return err
	}
	var stale *govstore.StaleFenceError
	switch {
	case errors.Is(err, govstore.ErrNotFound):
		return fmt.Errorf("%w: %v", os.ErrNotExist, err)
	case errors.Is(err, govstore.ErrInvalid):
		return fmt.Errorf("%v: %w", err, ErrInvalidInput)
	case errors.As(err, &stale):
		// The write's lease was taken over (its holder was judged gone) before it
		// committed. Like the ErrFenceHeld arm, the public text is the store's own phrase,
		// not its message: StaleFenceError names the current holder's host and pid and the
		// workspace, which are internal and stay on the cause.
		return Conflict("the workspace's governance write lease was taken over before this write committed; " +
			"retry the write").WithCause(err)
	case errors.Is(err, govstore.ErrConflict), errors.Is(err, govstore.ErrInvariant):
		return Conflict(err.Error()).WithCause(err)
	case errors.Is(err, govstore.ErrFenceHeld):
		// The workspace's write lease is held by a process that cannot be proven gone (on
		// another host, or one whose start marker could not be read). A retry may succeed
		// once the holder releases, so this is a 409 with a reason rather than a 500.
		return Conflict("the workspace's governance write lease is held by another process; " +
			"retry once it releases, or clear it with `xmustard-ops store lease-clear` if that holder is gone").WithCause(err)
	case errors.Is(err, govstore.ErrBusy):
		// Another writer held the store past its busy timeout (WS-N23). Wall-clock
		// contention is a lock, not a server fault: the same call can succeed once the
		// other writer finishes, so it answers 423 with the locked outcome instead of the
		// untyped 500 it used to fall through to.
		return Locked("the governance store is held by another writer; retry once it finishes").
			WithCause(fmt.Errorf("%w: %w", govstore.ErrBusy, err))
	}
	return err
}

// --- legacy import -----------------------------------------------------------------

// legacyImportHeavyFrom is the file size from which the import is heavy work, run in the
// heavy slot that govstore takes (and declares) for its legacy imports. A smaller file
// imports in about the time of one ordinary write, so it runs inline instead of queueing
// behind an index build or being refused under memory pressure. The store's resident
// line is govstore's own "govstore" budget component.
const legacyImportHeavyFrom = 1 << 20

// legacyImportMu serializes imports inside the process; the importer is idempotent, so
// another process importing the same file at once only finds its entries unchanged.
var legacyImportMu sync.Mutex

func legacyContextEntriesPath(dataDir, workspaceID string) string {
	return filepath.Join(dataDir, "workspaces", workspaceID, "context_entries.json")
}

// importLegacyContextEntries imports the workspace's legacy context_entries.json into
// the store once (a large file under the heavy slot), then moves the file aside as a backup. An
// unreadable or malformed file fails the call (fail closed) and stays in place, so an
// operator can repair it; the store never serves a half-imported workspace because the
// import is one transaction.
func importLegacyContextEntries(ctx context.Context, s *govstore.SQLStore, dataDir, workspaceID string) error {
	src := legacyContextEntriesPath(dataDir, workspaceID)
	info, err := os.Stat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	legacyImportMu.Lock()
	defer legacyImportMu.Unlock()
	f, err := os.Open(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil // imported by the caller that held the lock before us
	}
	if err != nil {
		return err
	}
	defer f.Close()
	_, threshold := contextDefaults(dataDir)
	rep, err := s.ImportContextEntriesJSON(ctx, workspaceID, bufio.NewReader(f), govstore.ImportOptions{
		Threshold: threshold,
		Inline:    info.Size() < legacyImportHeavyFrom,
	})
	if err != nil {
		return fmt.Errorf("import legacy memory for workspace %s: %w", workspaceID, err)
	}
	if rep.ConflictCount > 0 || rep.RelabelledCount > 0 || rep.WarningCount > 0 {
		log.Printf("memory import %s: imported=%d unchanged=%d conflicts=%d relabelled=%d warnings=%d",
			workspaceID, rep.Imported, rep.Unchanged, rep.ConflictCount, rep.RelabelledCount, rep.WarningCount)
	}
	backup := src + ".govstore-import.bak"
	if _, err := os.Stat(backup); err == nil {
		backup = fmt.Sprintf("%s.govstore-import.%d.bak", src, time.Now().UnixNano())
	}
	// Another process may have imported the same file and moved it aside first; the
	// import above was idempotent, so its entries are in the store either way.
	if err := os.Rename(src, backup); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// --- actors and repository state ---------------------------------------------------

// gitHead reads HEAD's commit and branch from the repository files, without spawning
// git. Worktrees and packed refs are followed; anything unreadable yields "".
func gitHead(root string) (sha, branch string) {
	if root == "" {
		return "", ""
	}
	gitDir := filepath.Join(root, ".git")
	if b, err := os.ReadFile(gitDir); err == nil { // a worktree: ".git" names its git dir
		dir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
		if !ok {
			return "", ""
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		gitDir = dir
	}
	head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return "", ""
	}
	ref, symbolic := strings.CutPrefix(strings.TrimSpace(string(head)), "ref: ")
	if !symbolic {
		return ref, "" // detached
	}
	branch = strings.TrimPrefix(ref, "refs/heads/")
	common := gitDir
	if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		if common = strings.TrimSpace(string(b)); !filepath.IsAbs(common) {
			common = filepath.Join(gitDir, common)
		}
	}
	for _, dir := range []string{gitDir, common} {
		if b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(ref))); err == nil {
			return strings.TrimSpace(string(b)), branch
		}
	}
	packed, err := os.ReadFile(filepath.Join(common, "packed-refs"))
	if err != nil {
		return "", branch
	}
	for _, line := range strings.Split(string(packed), "\n") {
		if hash, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok && name == ref {
			return hash, branch
		}
	}
	return "", branch
}

// --- projection ----------------------------------------------------------------------

// contextEntryFrom renders a store entry in the ContextEntry shape the API serves.
// Content is left empty; callers that return content read it bound to its digest.
func contextEntryFrom(e govstore.Entry, votes []govstore.Vote, anchors []govstore.Anchor) ContextEntry {
	ce := ContextEntry{
		ID: e.ID, WorkspaceID: e.WorkspaceID, Title: e.Title, Source: e.Source, Permission: e.Permission,
		Status: e.Status, Promoted: e.Promoted, Verifications: []ContextVerification{},
		RequiredVerifications: e.RequiredVerifications, RequireVerification: e.RequireVerification,
		VerificationMode: e.VerificationMode, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
		SearchTokens: e.SearchTokens, ContentDigest: e.ContentDigest,
		Revision: e.Revision, SupersededBy: e.SupersededBy, InvalidatedAt: e.InvalidatedAt, ExpiresAt: e.ExpiresAt,
		Supersedes: pendingSupersedes(e),
		Kind:       e.Kind, Topic: e.Topic, Tags: e.Tags, Quarantine: e.Metadata[govstore.MetaQuarantine],
		Description: e.Description, ValidFrom: e.ValidFrom, ValidFromCommit: e.ValidFromCommit,
		InvalidatedCommit: e.InvalidatedCommit, NeedsReverify: e.NeedsReverify, StaleSince: e.StaleSince,
		Scope: fallbackString(e.Scope, ScopeWorkspace), ScopeKey: e.ScopeKey,
	}
	if e.Tier == govstore.TierCore {
		ce.Tier = govstore.TierCore
	}
	if e.HeadRevision > e.Revision {
		ce.PendingRevision = e.HeadRevision
	}
	if e.Lifecycle != govstore.LifecycleActive {
		ce.Lifecycle = e.Lifecycle
	}
	for _, v := range votes {
		if v.Verdict == govstore.VerdictApprove || v.Verdict == govstore.VerdictReject {
			ce.Verifications = append(ce.Verifications, ContextVerification{
				Agent: v.Principal, Approve: v.Verdict == govstore.VerdictApprove, Note: v.Note, At: v.At,
			})
		}
	}
	for _, a := range anchors {
		if a.StaleSince != "" {
			ce.StaleAnchors = append(ce.StaleAnchors, a.Kind+":"+a.Value)
			ce.StaleCommit = cmp.Or(ce.StaleCommit, a.StaleCommit)
		}
		if a.Kind != govstore.AnchorPath {
			continue
		}
		if a.Declared {
			ce.Paths = append(ce.Paths, a.Value)
		}
		if h, ok := baselineHashes[a.BaselineState]; ok {
			if ce.PathHashes == nil {
				ce.PathHashes = map[string]string{}
			}
			ce.PathHashes[a.Value] = h(a)
		}
	}
	return ce
}

// baselineHashes renders a stored path baseline in the legacy PathHashes form; a path
// with no baseline is absent.
var baselineHashes = map[string]func(govstore.Anchor) string{
	govstore.BaselineHash:    func(a govstore.Anchor) string { return a.BaselineHash },
	govstore.BaselineMissing: func(govstore.Anchor) string { return pathMissingSentinel },
}

// pathBaselines is the inverse: PathHashes as store baselines.
func pathBaselines(hashes map[string]string) []govstore.Baseline {
	out := make([]govstore.Baseline, 0, len(hashes))
	for p, h := range hashes {
		b := govstore.Baseline{Kind: govstore.AnchorPath, Value: p, State: govstore.BaselineHash, Hash: h, BaselineKind: "file"}
		if h == pathMissingSentinel {
			b.State, b.Hash = govstore.BaselineMissing, ""
		}
		out = append(out, b)
	}
	return out
}

// loadEntryTx reads one entry of the workspace for a write. An entry of another
// workspace is reported missing, never touched.
func loadEntryTx(ctx context.Context, r govstore.Reader, workspaceID, entryID string) (govstore.Entry, ContextEntry, error) {
	e, ce, err := loadAnyEntryTx(ctx, r, workspaceID, entryID)
	if err == nil && e.Lifecycle != govstore.LifecycleActive {
		err = fmt.Errorf("entry %s: %w", entryID, os.ErrNotExist)
	}
	return e, ce, err
}

// loadAnyEntryTx reads one entry of the workspace in any lifecycle state, for history
// reads and lifecycle transitions.
func loadAnyEntryTx(ctx context.Context, r govstore.Reader, workspaceID, entryID string) (govstore.Entry, ContextEntry, error) {
	e, err := r.GetEntry(ctx, entryID)
	if err != nil {
		return govstore.Entry{}, ContextEntry{}, err
	}
	if e.WorkspaceID != workspaceID {
		return govstore.Entry{}, ContextEntry{}, fmt.Errorf("entry %s: %w", entryID, os.ErrNotExist)
	}
	ce, err := projectEntries(ctx, r, []govstore.Entry{e})
	if err != nil {
		return govstore.Entry{}, ContextEntry{}, err
	}
	return e, ce[0], nil
}

// projectEntries renders entries with their served votes and anchors (no content).
func projectEntries(ctx context.Context, r govstore.Reader, entries []govstore.Entry) ([]ContextEntry, error) {
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	votes, err := r.ServedVotes(ctx, ids)
	if err != nil {
		return nil, err
	}
	anchors, err := r.AnchorsFor(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]ContextEntry, len(entries))
	for i, e := range entries {
		out[i] = contextEntryFrom(e, votes[e.ID], anchors[e.ID])
	}
	return out, nil
}

// projectByID renders the given entries, in order, without content.
func projectByID(ctx context.Context, r govstore.Reader, ids []string) ([]ContextEntry, error) {
	entries := make([]govstore.Entry, 0, len(ids))
	for _, id := range ids {
		e, err := r.GetEntry(ctx, id)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return projectEntries(ctx, r, entries)
}

// storeListPage is how many entries one listing query reads.
const storeListPage = 500

// listWorkspaceEntries pages through the workspace's active entries matching f and
// renders them without content.
func listWorkspaceEntries(ctx context.Context, r govstore.Reader, f govstore.EntryFilter) ([]ContextEntry, error) {
	var out []ContextEntry
	f.Limit = storeListPage
	for {
		page, err := r.ListEntries(ctx, f)
		if err != nil {
			return nil, err
		}
		rendered, err := projectEntries(ctx, r, page)
		if err != nil {
			return nil, err
		}
		out = append(out, rendered...)
		if len(page) < storeListPage {
			return out, nil
		}
		f.AfterCursor = page[len(page)-1].Cursor
	}
}

// attachContent fills Content for entries from their served revisions. Content that no
// longer matches the digest the entry was rendered with is withheld: the entry is
// dropped and counted, never returned with another version's text.
func attachContent(ctx context.Context, r govstore.Reader, entries []ContextEntry) ([]ContextEntry, int, error) {
	ids := make([]string, len(entries))
	for i := range entries {
		ids[i] = entries[i].ID
	}
	contents, err := r.EntryContents(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	kept, withheld := entries[:0], 0
	for _, e := range entries {
		c, ok := contents[e.ID]
		if !ok || c.Withheld != "" || c.Digest != e.ContentDigest || contentDigest(c.Content) != e.ContentDigest {
			withheld++
			continue
		}
		e.Content = c.Content
		e.ContentDigest = "" // a transport field of the binding, not part of the served shape
		kept = append(kept, e)
	}
	return kept, withheld, nil
}

// --- governance write leases (WS-N6) -----------------------------------------------

// governanceWriteWait bounds how long one governance write waits before it runs: for this
// process's earlier writer on the workspace (the in-process gate) and for another
// process's live lease, together. It is deliberately longer than the store's
// DefaultBusyTimeout (5 s): the wait is for a live holder to finish its own write, which
// can itself take a few seconds under a bulk import or checkpoint, and treating that as a
// lock failure every time would make two healthy processes collide. It is not unbounded:
// a holder that never releases is answered with a 409 naming it, and the operator can
// clear it. A variable only so a test can shorten it.
var governanceWriteWait = time.Minute

// governanceGates serializes this process's governance writes per store and workspace,
// so two goroutines never both hold the lease: the second waits for the first to commit
// and release. The entry is reference-counted and removed when its last caller leaves,
// so the map is bounded by the writes in flight, not by every (store, workspace) pair
// that ever wrote: workspace ids come from callers, so an uncounted map would grow
// without bound.
var governanceGates = struct {
	sync.Mutex
	gates map[string]*governanceGate
}{gates: map[string]*governanceGate{}}

type governanceGate struct {
	ch   chan struct{}
	refs int
}

// acquireGovernanceGate takes the gate for key, creating it at refcount 0 when absent so
// it never blocks on creation. The returned release hands the slot back and drops the
// entry when it was the last user.
func acquireGovernanceGate(key string) (*governanceGate, func()) {
	governanceGates.Lock()
	g := governanceGates.gates[key]
	if g == nil {
		g = &governanceGate{ch: make(chan struct{}, 1)}
		governanceGates.gates[key] = g
	}
	g.refs++
	governanceGates.Unlock()
	return g, func() {
		governanceGates.Lock()
		g.refs--
		if g.refs == 0 {
			delete(governanceGates.gates, key)
		}
		governanceGates.Unlock()
	}
}

// governanceUpdate runs one governance mutation (propose, verify, promote, supersede,
// retract) under a fencing token: it takes the workspace's write lease, runs fn in a
// transaction that asserts the token before anything is written, then releases the lease.
// A late write from a writer whose lease was taken over is refused with a typed conflict
// instead of committing.
//
// The lease is per write, not per process, so two processes interleave writes exactly as
// they did under SQLite's own locking: the second waits for the first to release, then
// takes the next token. The token is what a takeover invalidates; nothing about holding a
// lease survives between writes. Consequences worth stating plainly:
//   - A superseded token is refused: a writer whose lease a later acquisition reclaimed
//     (its process was proven gone) cannot commit its late write.
//   - A live but stalled holder is waited for, not displaced: governanceWriteWait bounds
//     the wait and the caller then gets a typed conflict, because wall-clock time alone
//     never authorizes a takeover.
//   - The callers on this path are the entry-mutating governance writes (propose, verify,
//     promote, supersede, retract, edit, retire, restore and a tier change), including
//     what rides inside them: a vote's approval-evidence stamp and delegation guard, a
//     promotion's backdated valid_from. They are the ones contended over one entry. Other
//     writers (stale marking, baselines, the policy event, run outcomes and their
//     verdicts, review records, merge approvals, and the store writers listed next) are
//     not fenced: none changes an entry's lifecycle, votes or revisions, and each writes
//     beside a governance write the way any two SQLite writers do, which its own
//     transaction serializes.
//   - What a fenced writer reads to decide (its compare-and-set) is an existing entry's
//     row (lifecycle, served and head revision, digest), that entry's revision rows
//     (state and digest, and the content of the served, head and pending ones), their
//     votes, and the lease row. The unfenced store writers below never change one of
//     those rows, which is why the token need not cover them; govstore's
//     TestUnfencedWritersLeaveTheFencedRowsAlone pins each one's table set:
//   - The session ledger (its appends, trimLedger's per-session trim, and the recall
//     observability rows it carries, WS-N24) writes sessions and session_events (and
//     transcript_fts, through session_events' triggers). No fenced writer reads either.
//   - ShareMemory, the one writer behind POST /context/shares (WS-N8), reads the entry
//     and writes grants, applicability and their events: the applicability row records
//     the served revision it read, but nothing writes entries, revisions or votes.
//   - Retention (govstore ApplyRetention) deletes from session_events, sessions,
//     deliveries, evidence_meta, finished jobs and run_outcomes, none of them read by a
//     fenced writer; in revisions it drops only the content (content_dropped_*) of a
//     revision that is neither served, head nor pending, which no fenced writer reads
//     (the head is always the served or a pending revision), and it never changes a
//     revision's state or digest, which the schema's revisions_immutable trigger forbids.
//   - The legacy context_entries.json import (importLegacyContextEntries, run by
//     withMemoryStore before any fence is taken) does write entries, revisions and votes
//     (with their anchors, dedupe keys, search rows and events), but only for ids the
//     store does not hold: an id that exists
//     is counted unchanged or conflicting and left untouched, so the rows a fenced
//     writer read for an existing entry never move, and a fenced propose racing it on a
//     new id loses to the UNIQUE key, as two plain inserts would. The legacy
//     agent_feedback.json import writes path_feedback only.
//   - ctx bounds the waits (the in-process gate and the lease, one governanceWriteWait in
//     all); the write itself, once its lease is granted, runs on a context the caller
//     cannot cancel.
func governanceUpdate(ctx context.Context, dataDir, workspaceID string, fn func(govstore.Tx) error) error {
	if err := validateSafeID("workspace", workspaceID); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	path, err := filepath.Abs(memoryStorePath(dataDir))
	if err != nil {
		return err
	}
	// One budget bounds the whole wait, the in-process gate and the lease alike, so a
	// writer queued behind others in this process waits governanceWriteWait in all rather
	// than one budget per writer ahead of it, and gets the same 409 class when it runs out.
	waitCtx, cancel := context.WithTimeout(ctx, governanceWriteWait)
	defer cancel()
	// The gate is held for the whole write (take, write, release); its entry is dropped
	// when the last writer on this (store, workspace) leaves, so parallel writes on one
	// key share an entry only while they are in flight.
	gate, releaseGate := acquireGovernanceGate(path + "\x00" + workspaceID)
	select {
	case gate.ch <- struct{}{}:
	case <-waitCtx.Done():
		releaseGate()
		return governanceGateTimeout(ctx, workspaceID)
	}
	defer func() { <-gate.ch; releaseGate() }()

	var fence govstore.Fence
	if err := withMemoryStore(ctx, dataDir, workspaceID, func(s *govstore.SQLStore) error {
		var err error
		fence, err = s.AcquireWriteFenceBlocking(waitCtx, workspaceID, govstore.CurrentProcessFence())
		return err
	}); err != nil {
		// withMemoryStore mapped the error once, so this returns it as mapped: mapping it
		// again here was the double-map that doubled a 409's text on the wire.
		return err
	}
	// Release the lease whatever the write does; a release that lost a race is a no-op.
	// A release that loses to another writer's hold on the store (ErrBusy) is retried a
	// few times rather than logged and dropped: a dropped release leaves a live process
	// holding the lease, which every other writer then waits the full governanceWriteWait
	// for and answers 409. Only when it still fails is the leaked lease logged loudly, so
	// an operator knows to clear it.
	defer func() {
		if rerr := releaseGovernanceFence(ctx, dataDir, workspaceID, fence); rerr != nil {
			log.Printf("memory: LEAKED write lease %s (token %d, holder %s): release failed, another writer must wait "+
				"or the lease must be cleared with `xmustard-ops store lease-clear`: %v",
				workspaceID, fence.Token, fence.Holder, rerr)
		}
	}()
	// ctx bounds the waits only. Once the lease is held the write runs to completion on a
	// context the caller cannot cancel, so a disconnected client neither leaves a granted
	// lease idle nor abandons a write half-reported; the release above has its own budget.
	wctx := context.WithoutCancel(ctx)
	err = withMemoryStore(wctx, dataDir, workspaceID, func(s *govstore.SQLStore) error {
		return s.WithWriteFence(wctx, fence, fn)
	})
	// Already mapped once by withMemoryStore (see above): return it as it is.
	return err
}

// governanceGateTimeout answers a write whose budget ran out (or whose caller cancelled)
// while it waited for this process's earlier writer on the workspace. It is the lease
// wait's 409 class (ErrFenceHeld, conflict) with its own public text: the writer ahead is
// in this process, so the lease-clear advice of a stuck holder does not apply. Nothing
// is audited: no lease decision was made.
func governanceGateTimeout(ctx context.Context, workspaceID string) error {
	reason := "waited for the holder"
	if errors.Is(ctx.Err(), context.Canceled) {
		reason = "caller cancelled"
	}
	self := govstore.CurrentProcessFence()
	cause := &govstore.FenceHolderError{WorkspaceID: workspaceID, Holder: self.HolderName(), Host: self.Host,
		PID: self.PID, Reason: reason}
	return Conflict("another governance write on this workspace is still in progress in this process; " +
		"retry once it finishes").WithCause(cause)
}

// governanceReleaseRetry bounds how long a failed lease release is retried when another
// writer held the store (ErrBusy) at the moment the write finished.
const governanceReleaseRetry = 30 * time.Second

// releaseGovernanceFence frees the write lease after one governance write, retrying while
// the store is busy. A release is cheap (one UPDATE) and runs after the write committed,
// so it must not be the step that leaks a lease: the release gets its own retry budget,
// independent of the request's context, which may already be done.
func releaseGovernanceFence(ctx context.Context, dataDir, workspaceID string, fence govstore.Fence) error {
	rctx := context.WithoutCancel(ctx)
	deadline := time.Now().Add(governanceReleaseRetry)
	wait := 5 * time.Millisecond
	for {
		err := withMemoryStore(rctx, dataDir, workspaceID, func(s *govstore.SQLStore) error {
			return s.ReleaseWriteFence(rctx, fence)
		})
		if err == nil || !errors.Is(err, govstore.ErrBusy) || time.Now().Add(wait).After(deadline) {
			return err
		}
		select {
		case <-rctx.Done():
			return err
		case <-time.After(wait):
		}
		wait = min(wait*2, 100*time.Millisecond)
	}
}
