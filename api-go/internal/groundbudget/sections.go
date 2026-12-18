// Package groundbudget is the output-budget contract of the `ground` tool (WS-54,
// PAR-CTX-05 for ground). ground is the first call of every session, so its result is
// split into named sections, each with an importance rank and a per-section cap. A
// caller may select sections and a total max_chars. When the result does not fit, a
// documented degradation ladder reduces the least important section first, and a
// failure, stale or trust signal is never dropped silently: it survives as a count
// or flag, or moves to the output_budget report with a hint for getting it in full.
//
// The package is dependency-free (encoding/json only) so the MCP shim can validate
// arguments and render the contract's documentation without linking workspaceops.
package groundbudget

import (
	"fmt"
	"strconv"
	"strings"
)

// Budget bounds, in characters of the JSON result (enforced on its UTF-8 bytes,
// which are never fewer than its characters).
const (
	// DefaultMaxChars applies when max_chars is omitted from a budgeted call (the MCP
	// ground tool always budgets): about 1.5k tokens, inside the 10,000-character
	// additionalContext cap a SessionStart hook can inject.
	DefaultMaxChars = 6000
	// MinMaxChars is the smallest budget accepted: the always-returned summary
	// section plus a report of every other section omitted fits in it.
	MinMaxChars = 2000
	// MaxMaxChars is the evidence projection target (64 KiB): a larger ground result
	// would be reduced by evidence delivery anyway. Beyond it the retained
	// unbudgeted result (Recovery) is the way to the rest.
	MaxMaxChars = 65536
	// ReportMember is the result member that reports what the budget did.
	ReportMember = "output_budget"
	// DocsURI is the MCP resource that documents this contract.
	DocsURI = "xmustard://docs/tools"
)

// Member is one top-level member of the ground result.
type Member struct {
	Name string
	// Signal marks a failure, stale or trust signal. It is reduced at most to its
	// count (a list) or its flags (an object: every boolean plus its Keep keys),
	// never removed while its section is returned, and when the section is omitted
	// its value moves to output_budget.signals (a list or nested list as its length).
	Signal bool
	// Keep lists the keys an object member keeps at the counts stage, besides a
	// signal's booleans. Nil keeps the whole object (minus nested lists) for a
	// signal and drops it otherwise.
	Keep []string
}

// Section is a named group of result members with one importance rank.
type Section struct {
	Name string
	// Pinned sections are always returned: they are never omitted, only reduced.
	Pinned bool
	// Cap is the section's own budget in characters. It keeps one large section
	// from crowding out the others; it is lifted when the section is the only one
	// requested (besides the pinned summary, or the summary alone), so a caller can
	// get it in full.
	Cap     int
	Members []Member
	// Recover says how to get the section in full after it was reduced.
	Recover string
	Doc     string
}

// otherSection holds members no section declares. A test keeps every member of the
// ground result declared; this is the runtime safety net, ranked least important,
// treated as signals and reported by member name, so nothing a later change adds is
// dropped silently. It cannot be requested by name: only the retained unbudgeted
// result returns it in full once it was reduced.
const otherSection = "other"

// otherRecover is the recover hint of otherSection.
const otherRecover = "recover_uri (undeclared members cannot be requested by section)"

// sections are ordered most important first: the ladder reduces them in reverse.
var sections = []Section{
	{
		Name: "summary", Pinned: true, Cap: 2048,
		Members: []Member{
			{Name: "workspace_id"}, {Name: "summary"},
			{Name: "blocked_by_dirty_state", Signal: true}, {Name: "blocked_by_failing_verification", Signal: true},
			{Name: "unknown", Signal: true}, {Name: "generated_at"},
		},
		Recover: "ground sections=summary lifts its cap",
		Doc:     "one-line summary with every count, the blocked flags, and any fields ground could not determine",
	},
	{
		Name: "runs", Cap: 1536,
		Members: []Member{{Name: "recent_failed_runs", Signal: true}},
		Recover: "ground sections=runs max_chars=N; past 65536 chars, recover_uri; why_failed run_id=ID",
		Doc:     "failed, errored or cancelled runs, newest first",
	},
	{
		Name: "index", Cap: 3072,
		Members: []Member{
			{Name: "changed_files", Signal: true}, {Name: "dirty_symbols", Signal: true},
			{Name: "contract_breaks", Signal: true}, {Name: "broken_contracts", Signal: true},
			// how the dirty symbols were placed (C-HUNKGROUND): hunk, or file with its cause
			{Name: "granularity", Signal: true}, {Name: "granularity_cause", Signal: true},
			// callers outside the change that still name a broken export (C-SEVERED.1): a
			// signal, its rows reduced to their count, never dropped
			{Name: "broken_callers", Signal: true}, {Name: "broken_callers_truncated", Signal: true},
			{Name: "broken_caller_rows", Signal: true},
			// C-COMPANIONS: a lead from history, not a failure signal, so it may go
			// whole at the counts rung (its status and total stay until then)
			{Name: "likely_missed", Keep: []string{"basis", "status", "total"}},
			{Name: "coverage", Signal: true},
			// the answering generation's file/chunk/symbol counts with provenance; the
			// whole object is kept at the counts rung, so eligible_files, references and
			// edges are never dropped without a trace (a count is never silently lost)
			{Name: "index_status", Signal: true},
		},
		Recover: "ground sections=index max_chars=N; past 65536 chars, recover_uri",
		Doc:     "working-tree changes against HEAD, changed signatures in the order the index lists them, granularity (hunk: the dirty symbols are the innermost symbols the working changes' hunks touch, except that an untracked file and a file whose hunks touch no symbol (an import-only or top-level edit) list every symbol, and a file past a diff bound (a side past 1 MiB, more than 2000 hunks) every symbol whose text changed; ground lists none of them; impact's whole_files names the tracked files its own changed-since pass lists whole, with their cause, which may differ from ground's (an untracked file is not in that listing at all, and a changed-since answer at granularity file names none); a comment-only edit a cosmetic one and a contract break a signature hash changed since HEAD, or since an explicit baseline on the paths it took in; file: every symbol of each changed file, with granularity_cause saying why), broken_callers (the callers outside the change that still name an export it removed, re-signed or moved, by name match, a lower bound when broken_callers_truncated, with the first 5 in broken_caller_rows; unknown when the code index is behind HEAD or the working tree), likely_missed (the first 3 co-change companions of the changed files: files Git history says usually change with them but that this change has not touched, basis history, each {path, confidence, support, last_together, with, generated}; read from the resident core's cache only, so status not_cached means a background fill started and a later ground lists them, and impact scope= reads them at once), per-language symbol coverage, and index_status: the file, chunk and symbol counts of the generation that answered with its provenance (live, snapshot or advisory), generation and observed_at (null when no index answered, never zero)",
	},
	{
		Name: "memory", Cap: 2048,
		Members: []Member{
			{Name: "stale_memory", Signal: true}, {Name: "stale_memory_checked"}, {Name: "stale_memory_total"},
			{Name: "stale_memory_complete", Signal: true}, {Name: "memory_verification_modes", Signal: true},
			{Name: "pending_for_you", Signal: true}, {Name: "memory_pressure", Signal: true},
			{Name: "memory_revision", Signal: true},
			// a memory a change reached is a stale signal: reduced to its count, never dropped
			{Name: "at_risk_memories", Signal: true}, {Name: "at_risk_truncated"},
			// a signal: superseded, stale and removed memory is never dropped silently
			{Name: "memory_delta", Signal: true, Keep: []string{"since", "revision", "truncated"}},
			{Name: "onboarding", Signal: true, Keep: []string{"needed"}},
			{Name: "memory_budget", Keep: []string{"revision", "core_entries", "core_withheld", "tokens_est"}},
		},
		Recover: "ground sections=memory; recall flags each stale memory; recall status=awaiting_me lists pending_for_you",
		Doc: "promoted memory whose files drifted, the memories your changes reached (at_risk_memories: the working-tree changes and HEAD moves are looked up in the anchor index first, and each memory is marked needs_reverify), promoted memory by verification mode, the pending memory awaiting your " +
			"verification, memory pressure (core_pct, pending_count), the memory revision, what the session's standing-memory " +
			"projection pushes (memory_budget), onboarding when no memory is promoted, and with since_revision what changed " +
			"after that revision (memory_delta: added, changed, superseded, stale and removed entry ids)",
	},
	{
		// The consolidation queue is work waiting for an agent: it is a signal, because a job
		// that is never noticed is work never done, and its count alone does not say which.
		Name: "consolidation", Cap: 2048,
		Members: []Member{
			{Name: "consolidation_jobs", Signal: true, Keep: []string{"job_id", "kind", "candidate_ids"}},
			{Name: "consolidation_jobs_total", Signal: true},
			{Name: "consolidation_jobs_truncated", Signal: true},
		},
		Recover: "xmustard-ops memory jobs-list <workspace_id>; remember(job_id=) answers a job",
		Doc: "the consolidation jobs queued for an agent (job_id, kind, candidate_ids, evidence_refs, instructions), " +
			"each a question about memory that no job decides: the agent reads it and proposes, and promotion still " +
			"needs distinct-principal verification",
	},
	{
		Name: "session", Cap: 3072,
		// a handoff carries open failures and the proposals waiting for a verifier; a
		// capsule's stale_paths are a stale signal
		Members: []Member{
			{Name: "session_handoff", Signal: true, Keep: []string{"from_session", "status"}},
			{Name: "continuity", Signal: true}, {Name: "handoffs", Signal: true}, {Name: "last_sessions"},
			{Name: "recent_sessions"}, {Name: "relevant_sessions"}, {Name: "sessions_label"},
		},
		Recover: "ground sections=session max_chars=N; ground session_id=ID restores that session's snapshot",
		Doc:     "the prior session's handoff (its compaction snapshot, unexpired handles, proposals awaiting a distinct verifier, drift_stale; with session_id, your own session's to restore), what recent sessions left open, the latest handoff capsules with their stale paths, and the last sessions",
	},
	{
		Name: "drift", Cap: 1536,
		// Keep names Rust's DriftReport flags; a signal keeps every boolean anyway
		Members: []Member{
			{Name: "drift", Signal: true, Keep: []string{"stale", "has_baseline", "head_changed", "content_changed", "sibling_clone"}},
			// which baseline ground compared against, whether it was reset automatically,
			// and whether it took in uncommitted changes
			{Name: "baseline", Signal: true, Keep: []string{"head", "indexed_at", "auto", "dirty"}},
		},
		Recover: "ground sections=drift",
		Doc:     "whether the index baseline drifted from the working tree, and why; the baseline's HEAD, when and why it was built",
	},
	{
		Name: "principal", Cap: 512,
		// a trust signal: in open mode, memory this caller writes is
		// self_asserted_open_mode, never peer-verified
		Members: []Member{{Name: "principal", Signal: true, Keep: []string{"id", "role", "open_mode"}}},
		Recover: "ground sections=principal",
		Doc:     "the caller's identity and roles, and whether auth is off (open_mode)",
	},
}

// otherCap bounds the undeclared members together.
const otherCap = 1024

// SectionNames lists the names sections= accepts, most important first.
func SectionNames() []string {
	out := make([]string, len(sections))
	for i, s := range sections {
		out[i] = s.Name
	}
	return out
}

// SectionOf names the section that declares member ("" when none does).
func SectionOf(member string) string {
	for _, s := range sections {
		for _, m := range s.Members {
			if m.Name == member {
				return s.Name
			}
		}
	}
	return ""
}

// Request is a validated budget request.
type Request struct {
	// Sections selects sections by name; nil selects every section, including
	// members no section declares. The pinned summary is always selected.
	Sections map[string]bool
	MaxChars int
}

// ArgError rejects an argument; it names the argument so a caller can point at it.
type ArgError struct {
	Argument string
	Reason   string
	Extra    map[string]any
}

func (e *ArgError) Error() string { return fmt.Sprintf("argument %q %s", e.Argument, e.Reason) }

// parseSections validates a comma-separated section list. Blank selects every
// section (nil). Names are trimmed and deduplicated; an unknown name is rejected.
func parseSections(list string) (map[string]bool, *ArgError) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	valid := SectionNames()
	out := map[string]bool{}
	for _, part := range strings.Split(list, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if !contains(valid, name) {
			return nil, &ArgError{Argument: "sections", Reason: fmt.Sprintf("names unknown section %q; use: %s", name, strings.Join(valid, ", ")),
				Extra: map[string]any{"enum": valid}}
		}
		out[name] = true
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// parseMaxChars validates max_chars; blank is the default. Out-of-range values are
// rejected, never clamped.
func parseMaxChars(v string) (int, *ArgError) {
	v = strings.TrimSpace(v)
	if v == "" {
		return DefaultMaxChars, nil
	}
	n, err := strconv.Atoi(v)
	bounds := map[string]any{"minimum": MinMaxChars, "maximum": MaxMaxChars}
	if err != nil {
		return 0, &ArgError{Argument: "max_chars", Reason: "must be an integer", Extra: bounds}
	}
	if n < MinMaxChars || n > MaxMaxChars {
		return 0, &ArgError{Argument: "max_chars", Reason: fmt.Sprintf("must be between %d and %d (got %d); out-of-range values are rejected, not clamped",
			MinMaxChars, MaxMaxChars, n), Extra: bounds}
	}
	return n, nil
}

// ParseRequest validates the sections and max_chars arguments.
func ParseRequest(sectionList, maxChars string) (Request, *ArgError) {
	secs, aerr := parseSections(sectionList)
	if aerr != nil {
		return Request{}, aerr
	}
	n, aerr := parseMaxChars(maxChars)
	if aerr != nil {
		return Request{}, aerr
	}
	return Request{Sections: secs, MaxChars: n}, nil
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}
