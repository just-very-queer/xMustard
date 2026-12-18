package workspaceops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"xmustard/api-go/internal/budget"
	"xmustard/api-go/internal/rustcore"
)

// groundingIndex is the index section of `ground`: drift against the indexed
// baseline and the working-tree changes, with contract breaks on dirty symbols.
// A count is null (unknown) when the change-tracking result could not be decoded
// or lacks it; it is never reported as 0.
type groundingIndex struct {
	// changesRaw is the working-changes result, kept for the memory section's invalidation.
	changesRaw json.RawMessage
	Drift      json.RawMessage `json:"drift"`
	// Baseline is the index baseline drift and contract breaks compare against, after
	// the automatic policy ran (see maintainBaseline); null, and listed unknown, when
	// there is none.
	Baseline        *GroundBaseline `json:"baseline"`
	ChangedFiles    *int            `json:"changed_files"`
	DirtySymbols    *int            `json:"dirty_symbols"`
	ContractBreaks  *int            `json:"contract_breaks"`
	BrokenContracts []string        `json:"broken_contracts,omitempty"`
	// Granularity says how the dirty symbols were placed (C-HUNKGROUND): `hunk`, the
	// innermost symbols the working changes' hunks touch, each with its change class
	// (but an untracked file, and one whose hunks touch no symbol, list every symbol,
	// and one past a diff bound every symbol whose text changed; ground names none of
	// them, and impact's whole_files names the tracked files its own changed-since pass
	// lists whole, with their cause, which may differ from ground's: an untracked file
	// is not in that listing at all, and a changed-since answer at granularity file
	// names none);
	// `file`, every symbol of each changed file, with GranularityCause saying why.
	// Empty when the working changes could not be read or the core does not say.
	Granularity      string `json:"granularity,omitempty"`
	GranularityCause string `json:"granularity_cause,omitempty"`
	// BrokenCallers (C-SEVERED.1) counts the callers outside the change that still name
	// an export the change removed, re-signed or moved away from them (the diff since
	// the baseline's HEAD, its severed_callers_total); BrokenCallerRows are the first
	// [maxBrokenCallerRows] of them. Null, and listed unknown, when it could not be read.
	// BrokenCallersTruncated says the count is a lower bound: the core stopped reading
	// one name's references at its scan cap.
	BrokenCallers          *int           `json:"broken_callers"`
	BrokenCallersTruncated bool           `json:"broken_callers_truncated,omitempty"`
	BrokenCallerRows       []BrokenCaller `json:"broken_caller_rows,omitempty"`
	// LikelyMissed (C-COMPANIONS) is the top companions of the working changes: files
	// that Git history says usually change with them, read from the resident core's
	// cache only (ground never starts Git for them). Absent without changed files.
	LikelyMissed *LikelyMissed `json:"likely_missed,omitempty"`
	// Coverage is the symbol graph's coverage block, the one search, explain and
	// impact report: whether it is complete and, per language pack, how many files
	// were extracted with a grammar in one parse (supported), had no grammar in this
	// build (unsupported), parsed with errors (failed), were extracted lexically past
	// the parse bounds (bound_exceeded), or were parsed in windows of top-level units,
	// all of them (segmented_parse) or with some extracted lexically (partial_lexical).
	// A file not fully parsed counts in failed, bound_exceeded or partial_lexical.
	// It comes from the same source they read: the code index's snapshot when the
	// root has one (as of its last generation; ground does not refresh the index, as
	// its subsystems section does not), else the legacy graph. Its freshness block
	// says which: the snapshot generation, the watcher state and the last index
	// run's counters (reparsed, reresolved, escalated).
	Coverage json.RawMessage `json:"coverage"`
	// IndexStatus is the file/chunk/symbol counts of the generation that answered,
	// with where they came from (WS-N20): the code index's own generation, read from
	// the same call as Coverage, so the counts and the generation agree. null, and
	// listed unknown, when the core does not report it.
	IndexStatus *IndexStatus `json:"index_status"`
}

// BrokenCaller is one caller of ground's broken_callers: a use, outside the change, of
// the old name of an export the change broke (a name match: a namesake's use reads the
// same; drop_cause says the resolver could not bind it there).
type BrokenCaller struct {
	// Symbol is the changed export, Change how it changed (removed, signature, moved).
	Symbol     string `json:"symbol"`
	SymbolPath string `json:"symbol_path"`
	Change     string `json:"change"`
	Path       string `json:"path"`
	Line       int    `json:"line"`
	Caller     string `json:"caller,omitempty"`
	DropCause  string `json:"drop_cause,omitempty"`
}

// maxBrokenCallerRows bounds ground's broken_caller_rows.
const maxBrokenCallerRows = 5

// IndexStatus is the index-status payload (WS-N20, OQ-N20 default): the file, chunk
// and symbol counts of the generation that answered, `provenance` saying what answered
// (live: a one-shot store read; snapshot: the resident service's in-memory snapshot;
// advisory: no readable index), `generation` naming that snapshot and `observed_at`
// when the answering call read it. `observed_at` is the time of the call for every
// provenance, not the instant a snapshot was loaded: a snapshot may have been resident
// for minutes and may trail the store, so `generation`, not the timestamp, says which
// index state the counts describe. A count is null when unknown — advisory, a store
// mid-update, or a generation whose counts could not be read — and zero only when a
// generation that was read holds none, so an absent index is distinguishable from an
// empty populated one.
type IndexStatus struct {
	Provenance    string `json:"provenance"`
	Generation    *int64 `json:"generation"`
	ObservedAt    string `json:"observed_at"`
	Files         *int   `json:"files"`
	EligibleFiles *int   `json:"eligible_files"`
	Chunks        *int   `json:"chunks"`
	Symbols       *int   `json:"symbols"`
	References    *int   `json:"references"`
	Edges         *int   `json:"edges"`
	Complete      *bool  `json:"complete"`
}

// Index provenance values. Adding one is a contract change, not just a string.
const (
	IndexProvenanceLive     = "live"
	IndexProvenanceSnapshot = "snapshot"
	IndexProvenanceAdvisory = "advisory"
)

// trustedIndexStatus reports whether st can be shown: a known provenance, an
// observed_at, and a generation whenever an index answered. A live or snapshot payload
// without a generation would claim counts a caller could not tie to any snapshot, and
// an advisory one must carry none (its counts are null).
func trustedIndexStatus(st *IndexStatus) bool {
	if st == nil || st.ObservedAt == "" {
		return false
	}
	switch st.Provenance {
	case IndexProvenanceLive, IndexProvenanceSnapshot:
		return st.Generation != nil
	case IndexProvenanceAdvisory:
		return st.Generation == nil
	}
	return false
}

// GroundBaseline is ground's view of the index baseline (PAR-FRESH-06): the HEAD it
// was taken at, when, whether it was built automatically, and why. Dirty says it took
// in uncommitted changes to tracked files (an explicit rebaseline of a dirty worktree),
// whose contract breaks it then does not report; an automatic baseline never does.
// Held says why a due automatic rebuild did not run (another build in progress, an
// unreadable baseline, a failure).
type GroundBaseline struct {
	Head      *string `json:"head"`
	IndexedAt string  `json:"indexed_at"`
	Auto      bool    `json:"auto"`
	Reason    string  `json:"reason"`
	Dirty     bool    `json:"dirty"`
	Held      string  `json:"held,omitempty"`
}

// build fills the index section. A workspace that does not resolve is an error — ground
// cannot answer for it, and the route answers 404 — but past that point a failure is
// the section's, not the call's: a core or git error on the drift or the working
// changes leaves those members null and listed unknown with the reason, so an agent
// still gets the runs, memory and session it asked for and can tell that the change
// picture is missing rather than reading it as "nothing changed". Two failures stay
// the call's own: the caller going away (the answer reaches nobody) and a refusal by
// the memory governor (503 overloaded is the backpressure signal, and degrading it to
// unknown would hide it).
func (s *groundingIndex) build(ctx context.Context, dataDir, workspaceID string) ([]GroundingUnknown, error) {
	if _, _, err := resolveChangeRootCtx(ctx, dataDir, workspaceID); err != nil {
		return nil, err
	}
	awaitRegistrationBaseline(ctx, dataDir, workspaceID)
	indexFailure := func(err error) bool {
		return err != nil && !errors.Is(err, budget.ErrOverloaded) && ctx.Err() == nil
	}
	var unknown []GroundingUnknown
	drift, err := WorkspaceDriftCtx(ctx, dataDir, workspaceID)
	switch {
	case err == nil:
		// ground never waits for the heavy slot or another build: either holds the rebuild
		// to a later call
		drift, held := maintainBaseline(budget.WithoutHeavyWait(ctx), dataDir, workspaceID, drift, groundTrigger)
		if json.Valid(drift) {
			s.Drift = drift
		} else {
			unknown = append(unknown, GroundingUnknown{Field: "drift", Reason: "drift result is not valid JSON"})
		}
		if u := s.fillBaseline(drift, held); u != nil {
			unknown = append(unknown, *u)
		}
	case indexFailure(err):
		reason := "drift failed: " + err.Error()
		unknown = append(unknown, GroundingUnknown{Field: "drift", Reason: reason},
			GroundingUnknown{Field: "baseline", Reason: reason})
	default:
		return nil, err
	}
	unknown = append(unknown, s.buildCoverage(ctx, dataDir, workspaceID)...)
	changesRaw, err := WorkspaceWorkingChangesCtx(ctx, dataDir, workspaceID)
	switch {
	case err == nil:
		s.changesRaw = changesRaw
		unknown = append(unknown, s.buildChanges(changesRaw)...)
		s.buildLikelyMissed(ctx, dataDir, workspaceID)
	case indexFailure(err):
		reason := "working changes failed: " + err.Error()
		for _, f := range []string{"changed_files", "dirty_symbols", "contract_breaks"} {
			unknown = append(unknown, GroundingUnknown{Field: f, Reason: reason})
		}
	default:
		return nil, err
	}
	severed, err := s.buildSevered(ctx, dataDir, workspaceID)
	switch {
	case err == nil:
		return append(unknown, severed...), nil
	case indexFailure(err):
		return append(unknown, GroundingUnknown{Field: "broken_callers", Reason: "severed callers failed: " + err.Error()}), nil
	default:
		return nil, err
	}
}

// buildSevered fills broken_callers (C-SEVERED.1) from the core's diff-to-symbol
// changes since the baseline's HEAD (the working tree against it, untracked files
// included; HEAD when there is no baseline), walk skipped: the callers outside the
// change that still name a removed, re-signed or moved export. With no changed file
// there is nothing to sever, and no process is started. A core refusal (a baseline HEAD
// the repository no longer has) is the section's unknown, not the call's error.
//
// The callers are the code index's references in files outside the diff, exact only
// while the index holds those files as they are now. So when an index answered the
// coverage, it is first brought to the identity this read observes, as every graph read
// does (a bounded wait, no refresh while heavy work holds the slot), and the core reads
// no count from an index behind HEAD or that identity: broken_callers is then unknown
// with the reason. Without an index nothing is refreshed: ground never builds one.
func (s *groundingIndex) buildSevered(ctx context.Context, dataDir, workspaceID string) ([]GroundingUnknown, error) {
	if s.ChangedFiles != nil && *s.ChangedFiles == 0 {
		zero := 0
		s.BrokenCallers = &zero
		return nil, nil
	}
	root, _, err := resolveChangeRootCtx(ctx, dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	args := []string{"changes"}
	if st := s.IndexStatus; st != nil && st.Provenance != IndexProvenanceAdvisory {
		args = append(args, ensureCodeIndex(ctx, root).flags()...)
	}
	if b := s.Baseline; b != nil && b.Head != nil && *b.Head != "" {
		args = append(args, "--scope=compare", "--base="+*b.Head)
	} else {
		args = append(args, "--scope=workspace")
	}
	args = append(args, "--severed-only=true", root, workspaceID)
	out, err := rustcore.RunSymbolgraph(ctx, args...)
	var refusal *rustcore.Refusal
	if errors.As(err, &refusal) {
		return []GroundingUnknown{{Field: "broken_callers", Reason: "severed callers refused: " + refusal.Reason}}, nil
	}
	if err != nil {
		return nil, err
	}
	return s.fillSevered(out), nil
}

// buildLikelyMissed fills likely_missed from the working changes and the drift's
// current HEAD, cache-only (see likelyMissed). Nothing is listed without changed files.
func (s *groundingIndex) buildLikelyMissed(ctx context.Context, dataDir, workspaceID string) {
	var changes struct {
		Total *int `json:"changed_files_total"`
		Files []struct {
			Path string `json:"path"`
		} `json:"changed_files"`
	}
	if json.Unmarshal(s.changesRaw, &changes) != nil || len(changes.Files) == 0 {
		return
	}
	paths := make([]string, 0, len(changes.Files))
	for _, f := range changes.Files {
		paths = append(paths, f.Path)
	}
	if changes.Total != nil && *changes.Total > len(paths) {
		// the listing was cut: the change set is larger than the paths it names
		s.LikelyMissed = &LikelyMissed{Basis: "history", Status: "skipped", Companions: []json.RawMessage{},
			Reason: "the change set has more than 50 paths"}
		return
	}
	var drift struct {
		Head string `json:"current_head"`
	}
	_ = json.Unmarshal(s.Drift, &drift)
	root, _, err := resolveChangeRootCtx(ctx, dataDir, workspaceID)
	if err != nil {
		return
	}
	s.LikelyMissed = likelyMissed(ctx, root, drift.Head, paths)
}

// fillSevered reads broken_callers and its first rows from a changes result. The count
// and its rows come together or not at all: an unknown count has no rows beside it.
func (s *groundingIndex) fillSevered(raw []byte) []GroundingUnknown {
	var res struct {
		Total     *int     `json:"severed_callers_total"`
		Unknown   string   `json:"severed_callers_unknown"`
		Partial   bool     `json:"partial"`
		Notes     []string `json:"notes"`
		Freshness *struct {
			Status        string `json:"status"`
			IndexedCommit string `json:"indexed_commit"`
			Head          string `json:"head"`
		} `json:"freshness"`
		Symbols []struct {
			Name    string `json:"name"`
			Path    string `json:"path"`
			Change  string `json:"change"`
			Severed *struct {
				Truncated bool `json:"truncated"`
				Callers   []struct {
					Path      string `json:"path"`
					Line      int    `json:"line"`
					Caller    string `json:"caller"`
					DropCause string `json:"drop_cause"`
				} `json:"callers"`
			} `json:"severed_callers"`
		} `json:"changed_symbols"`
	}
	unknown := func(reason string) []GroundingUnknown {
		return []GroundingUnknown{{Field: "broken_callers", Reason: reason}}
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return unknown("changes result undecodable: " + err.Error())
	}
	switch f := res.Freshness; {
	case res.Unknown != "":
		return unknown(res.Unknown)
	case res.Total == nil:
		return unknown("the graph has no reference table to read callers from (no code index)")
	case res.Partial:
		// some changed files were not read: a count would read as complete
		return unknown("partial: " + strings.Join(res.Notes, "; "))
	case f == nil:
		return unknown("the changes result carries no index freshness, so its references cannot be vouched for")
	case f.Status != "current":
		// the core answers no count from such an index; a count beside it is not taken
		return unknown(fmt.Sprintf("the code index is %s against HEAD (indexed commit %s, HEAD %s)",
			f.Status, fallbackString(f.IndexedCommit, "none"), fallbackString(f.Head, "none")))
	}
	for _, sym := range res.Symbols {
		if sym.Severed == nil {
			continue
		}
		s.BrokenCallersTruncated = s.BrokenCallersTruncated || sym.Severed.Truncated
		for _, c := range sym.Severed.Callers {
			if len(s.BrokenCallerRows) == maxBrokenCallerRows {
				break
			}
			s.BrokenCallerRows = append(s.BrokenCallerRows, BrokenCaller{Symbol: sym.Name, SymbolPath: sym.Path, Change: sym.Change,
				Path: c.Path, Line: c.Line, Caller: c.Caller, DropCause: c.DropCause})
		}
	}
	s.BrokenCallers = res.Total
	return nil
}

// fillBaseline fills Baseline from drift; without a baseline it stays null and is
// reported unknown with the reason.
func (s *groundingIndex) fillBaseline(drift json.RawMessage, held string) *GroundingUnknown {
	var st baselineState
	if err := json.Unmarshal(drift, &st); err != nil {
		return &GroundingUnknown{Field: "baseline", Reason: "drift result undecodable: " + err.Error()}
	}
	switch {
	case st.HasBaseline == nil:
		return &GroundingUnknown{Field: "baseline", Reason: "drift result does not say whether a baseline exists"}
	case !*st.HasBaseline && st.Error != "":
		return &GroundingUnknown{Field: "baseline", Reason: "no index baseline, and drift could not fingerprint the worktree to build one: " + st.Error}
	case !*st.HasBaseline:
		return &GroundingUnknown{Field: "baseline", Reason: fallbackString(held, "no index baseline exists")}
	case st.IndexedAt == nil || st.Reason == nil:
		return &GroundingUnknown{Field: "baseline", Reason: "drift result lacks the baseline's indexed_at or reason"}
	}
	s.Baseline = &GroundBaseline{
		Head: st.Head, IndexedAt: *st.IndexedAt, Auto: *st.Reason != BaselineAdmin, Reason: *st.Reason,
		// a core that does not say is taken as dirty: the flag errs toward caution
		Dirty: st.Dirty == nil || *st.Dirty, Held: held,
	}
	return nil
}

// buildChanges fills the change counts from the working-changes result. A count is
// null and listed unknown when the core names it unknown (a failed listing, a partial
// symbol pass, no baseline to compare signatures against) or the result lacks it.
func (s *groundingIndex) buildChanges(raw json.RawMessage) []GroundingUnknown {
	var changes struct {
		ChangedFiles      *[]json.RawMessage `json:"changed_files"`
		ChangedFilesTotal *int               `json:"changed_files_total"`
		DirtySymbolsTotal *int               `json:"dirty_symbols_total"`
		ContractBreaks    *int               `json:"contract_breaks"`
		Granularity       string             `json:"granularity"`
		GranularityCause  string             `json:"granularity_cause"`
		DirtySymbols      *[]struct {
			Path            string `json:"path"`
			Symbol          string `json:"symbol"`
			ContractBreak   bool   `json:"contract_break"`
			SignatureChange string `json:"signature_change"`
		} `json:"dirty_symbols"`
		Unknown []GroundingUnknown `json:"unknown"`
	}
	fields := []string{"changed_files", "dirty_symbols", "contract_breaks"}
	if err := json.Unmarshal(raw, &changes); err != nil {
		unknown := make([]GroundingUnknown, 0, len(fields))
		for _, f := range fields {
			unknown = append(unknown, GroundingUnknown{Field: f, Reason: "working-changes result undecodable: " + err.Error()})
		}
		return unknown
	}
	s.Granularity, s.GranularityCause = changes.Granularity, changes.GranularityCause
	if changes.DirtySymbols != nil {
		broken := []string{}
		for _, sym := range *changes.DirtySymbols {
			if sym.ContractBreak {
				broken = append(broken, fmt.Sprintf("%s in %s (%s)", sym.Symbol, sym.Path, sym.SignatureChange))
			}
		}
		s.BrokenContracts = broken
	}
	reported := map[string]string{}
	for _, u := range changes.Unknown {
		reported[u.Field] = u.Reason
	}
	counts := []struct {
		field string
		dst   **int
		value *int
	}{
		// the totals count past the listing caps; a core without them lists everything
		{"changed_files", &s.ChangedFiles, firstPresent(changes.ChangedFilesTotal, lengthOf(changes.ChangedFiles))},
		{"dirty_symbols", &s.DirtySymbols, firstPresent(changes.DirtySymbolsTotal, lengthOf(changes.DirtySymbols))},
		{"contract_breaks", &s.ContractBreaks, changes.ContractBreaks},
	}
	var unknown []GroundingUnknown
	for _, c := range counts {
		reason, isReported := reported[c.field]
		switch {
		case isReported:
			unknown = append(unknown, GroundingUnknown{Field: c.field, Reason: reason})
		case c.value != nil:
			*c.dst = c.value
		default:
			unknown = append(unknown, GroundingUnknown{Field: c.field, Reason: "working-changes result has no " + c.field})
		}
	}
	return unknown
}

// lengthOf is the length of a decoded list, nil when the list was absent or null.
func lengthOf[T any](list *[]T) *int {
	if list == nil {
		return nil
	}
	n := len(*list)
	return &n
}

// firstPresent is the first non-nil value.
func firstPresent(values ...*int) *int {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

// buildCoverage fills Coverage and IndexStatus; a failure leaves either null and is
// reported unknown, never as a complete or empty coverage.
func (s *groundingIndex) buildCoverage(ctx context.Context, dataDir, workspaceID string) []GroundingUnknown {
	root, _, err := resolveChangeRootCtx(ctx, dataDir, workspaceID)
	if err != nil {
		return []GroundingUnknown{{Field: "coverage", Reason: "workspace root unavailable: " + err.Error()}}
	}
	// the watcher keeps the index fresh for later reads; the block's freshness says
	// which generation answered and the watcher's state (WS-15)
	rustcore.WatchRoot(ctx, canonicalRoot(root))
	out, err := rustcore.RunSymbolgraph(ctx, "coverage", root, workspaceID)
	if err != nil {
		return []GroundingUnknown{{Field: "coverage", Reason: "symbol graph coverage failed: " + err.Error()}}
	}
	var probe struct {
		Languages   map[string]json.RawMessage `json:"languages"`
		IndexStatus *IndexStatus               `json:"index_status"`
	}
	if json.Unmarshal(out, &probe) != nil || probe.Languages == nil {
		return []GroundingUnknown{{Field: "coverage", Reason: "symbol graph coverage has no languages"}}
	}
	s.Coverage = out
	// the index-status payload (WS-N20): counts for the generation that answered. A
	// core that does not report it leaves it null and listed unknown; a payload with an
	// unknown provenance or no observed_at is not trusted either, since a caller could
	// not then tell which generation the counts describe.
	var unknown []GroundingUnknown
	if st := probe.IndexStatus; trustedIndexStatus(st) {
		s.IndexStatus = st
	} else {
		unknown = append(unknown, GroundingUnknown{Field: "index_status", Reason: "symbol graph coverage has no index_status with a known provenance and observed_at"})
	}
	return unknown
}
