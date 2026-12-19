package workspaceops

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"xmustard/api-go/internal/rustcore"
)

// Edit-location prediction (WS-N18, PAR-RET-10). Given an issue's text and the code
// index, the core ranks candidate edit locations (path, symbol, line span, score and
// reason) and reports an `exact | lower_bound` completeness marker. It is OQ-N18's
// default: opt-in, additive, and lower_bound unless completeness is proven. It reads
// only the index, never the working tree, so it is deterministic and model-free.

// EditLocationCandidates is the core's cap on one answer. It matches
// `xmustard_core::index::editloc::MAX_CANDIDATES`; TestEditLocationCapMatchesTheCore pins
// the two so they cannot drift.
const EditLocationCandidates = 20

// EditLocationRequest is one prediction call.
type EditLocationRequest struct {
	// IssueText is the issue's own wording: title, summary and impact joined.
	IssueText string
	// Limit is the page size; 0 takes the core's cap.
	Limit int
}

// EditLocationCandidate is one ranked edit location, as the core reports it.
type EditLocationCandidate struct {
	Path        string   `json:"path"`
	Symbol      *string  `json:"symbol,omitempty"`
	Kind        *string  `json:"kind,omitempty"`
	LineSpan    [2]int   `json:"line_span"`
	Score       int      `json:"score"`
	Reasons     []string `json:"reasons"`
	Granularity string   `json:"granularity"`
	// uid is the owning declaration's stable UID when the core names one. It is not
	// part of the `edit_locations` block; the task search's edit-location lane fuses
	// by it (C-FRAMES.2).
	uid string
}

// editLocationWireCandidate is a candidate as the core sends it, with its UID.
type editLocationWireCandidate struct {
	EditLocationCandidate
	UID string `json:"uid"`
}

// EditLocationResult is the additive prediction block. It is never null-counted: a
// missing index answers `total` 0 with `completeness` `lower_bound` and a cause, never
// "exact zero".
type EditLocationResult struct {
	Candidates          []EditLocationCandidate `json:"candidates"`
	Total               int                     `json:"total"`
	CandidatesTruncated bool                    `json:"candidates_truncated"`
	Completeness        string                  `json:"completeness"`
	Causes              []string                `json:"causes"`
	QueryTerms          []string                `json:"query_terms"`
	Freshness           json.RawMessage         `json:"freshness,omitempty"`
	Coverage            json.RawMessage         `json:"coverage,omitempty"`
}

// editLocationWire is the core's answer as the Go side decodes it.
type editLocationWire struct {
	Candidates          []editLocationWireCandidate `json:"candidates"`
	Total               int                         `json:"total"`
	CandidatesTruncated bool                        `json:"candidates_truncated"`
	Completeness        string                      `json:"completeness"`
	Causes              []string                    `json:"causes"`
	QueryTerms          []string                    `json:"query_terms"`
	Degradations        []string                    `json:"degradations"`
	Freshness           json.RawMessage             `json:"freshness"`
	Coverage            json.RawMessage             `json:"coverage"`
}

// PredictEditLocations runs `symbolgraph edit-location` for one issue text. The req is
// the same identity-stamped read search uses: ensureCodeIndex brings the index to the
// repository identity and the key leads the core's flags.
func PredictEditLocations(ctx context.Context, dataDir, workspaceID string, req EditLocationRequest) (*EditLocationResult, error) {
	text := strings.TrimSpace(req.IssueText)
	if text == "" {
		return nil, fmt.Errorf("issue text is empty: %w", ErrInvalidInput)
	}
	root, _, err := resolveChangeRootCtx(ctx, dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	res, _, err := predictEditLocationsAt(ctx, root, workspaceID, ensureCodeIndex(ctx, root), text, req.Limit)
	return res, err
}

// predictEditLocationsAt runs `symbolgraph edit-location` for one non-empty text at the
// identity read carries, and returns the normalised result with the core's own
// degradations (the code index not answering this read, for one), which the context
// packet's block does not carry and the task search's edit-location lane names.
func predictEditLocationsAt(ctx context.Context, root, workspaceID string, read codeIndexRead, text string, limit int) (*EditLocationResult, []string, error) {
	if limit <= 0 || limit > EditLocationCandidates {
		limit = EditLocationCandidates
	}
	// the subcommand leads as a literal (the core-call scan reads it), then the flags,
	// then the positionals: the core stops reading flags at the root, so an issue text
	// that looks like a flag stays text.
	args := []string{"edit-location"}
	args = append(append(args, read.flags()...), "--limit="+strconv.Itoa(limit), root, workspaceID, text)
	out, err := rustcore.RunSymbolgraph(ctx, args...)
	if err != nil {
		return nil, nil, err
	}
	var wire editLocationWire
	if err := json.Unmarshal(out, &wire); err != nil {
		return nil, nil, fmt.Errorf("decode edit-location: %w", err)
	}
	// The core answers arrays, but a degraded or older core can omit a member or send
	// null. Normalise to empty slices here so every `edit_locations` block carries
	// array-typed members (`"candidates":[]`, not `"candidates":null`), matching what the
	// failure branch in BuildIssueContextPacketWith already builds.
	candidates := make([]EditLocationCandidate, len(wire.Candidates))
	for i, c := range wire.Candidates {
		candidates[i] = c.EditLocationCandidate
		candidates[i].uid = c.UID
	}
	causes := wire.Causes
	if causes == nil {
		causes = []string{}
	}
	terms := wire.QueryTerms
	if terms == nil {
		terms = []string{}
	}
	// OQ-N18's default is `lower_bound` unless completeness is proven. Anything but the
	// literal `exact` or `lower_bound` — a member an older core omitted, a value a future
	// core may add — is a lower bound, and names itself as a cause rather than rendering
	// as `Edit locations ():`.
	completeness := wire.Completeness
	if completeness != "exact" && completeness != "lower_bound" {
		completeness = "lower_bound"
		causes = append(causes, "the core reported no recognised completeness marker ("+strconv.Quote(wire.Completeness)+"), so the answer is a lower bound")
	}
	return &EditLocationResult{
		Candidates:          candidates,
		Total:               wire.Total,
		CandidatesTruncated: wire.CandidatesTruncated,
		Completeness:        completeness,
		Causes:              causes,
		QueryTerms:          terms,
		Freshness:           wire.Freshness,
		Coverage:            wire.Coverage,
	}, wire.Degradations, nil
}

// editLocationPrompt is the issue's own wording: what ranks what to edit. It is title,
// summary and impact only, so the prediction tracks the issue and not the workspace's
// operational history.
func editLocationPrompt(issue issueRecord) string {
	parts := []string{strings.TrimSpace(issue.Title)}
	for _, text := range []*string{issue.Summary, issue.Impact} {
		if text != nil && strings.TrimSpace(*text) != "" {
			parts = append(parts, strings.TrimSpace(*text))
		}
	}
	return strings.Join(parts, " ")
}
