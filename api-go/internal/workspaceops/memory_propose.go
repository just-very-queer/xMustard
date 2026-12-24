package workspaceops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"xmustard/api-go/internal/dedupe"
	"xmustard/api-go/internal/govstore"
	"xmustard/api-go/internal/injection"
	"xmustard/api-go/internal/lazyre"
	"xmustard/api-go/internal/redact"
)

// Context governance: the trust layer for the MCP context engine. Agents don't
// write straight into shared context — they PROPOSE an entry, which other agents
// VERIFY. An entry is promoted into the active (shared) context only once enough
// distinct agents have approved it. Entries carry a permission: "readonly" entries
// can never be mutated after promotion (only superseded by a new proposal). A
// per-workspace/global toggle decides whether multi-agent verification is required
// at all — "run it through multiple agents, or not". The state lives in the govstore
// database (memory_store.go); the files memory_propose, memory_verify, memory_edit and
// memory_recall hold the kernel's operations.

// Verification modes record HOW a promoted memory earned its place in shared
// context, so an agent can weigh a peer-verified fact above a self-asserted one. The
// rule that assigns them is govstore.VerificationMode.
const (
	// VerificationPeer: a quorum of distinct authenticated principals other than the
	// author approved it.
	VerificationPeer = govstore.ModePeerVerified
	// VerificationSelfAssertedOpen: promoted on its author's own word because the API
	// runs without credentials (open mode). Every caller is then OpenModeIdentity, so
	// no peer quorum can form.
	VerificationSelfAssertedOpen = govstore.ModeSelfAssertedOpenMode
	// VerificationSingleAgent: promoted on the author's own authenticated word because
	// the operator opted out of multi-agent verification.
	VerificationSingleAgent = govstore.ModeSingleAgent
)

// OpenModeIdentity is the one identity every unauthenticated caller collapses to when
// no credentials are configured, so fabricated names cannot pose as distinct verifiers.
const OpenModeIdentity = govstore.OpenModeIdentity

// ErrNotEntryAuthor: only an entry's author or an admin may amend its content.
var ErrNotEntryAuthor = errors.New("only the entry's author or an admin may edit it")

// ErrVerifierRequired: casting a verdict (a retire of promoted memory is a retract
// verdict) or reading unverified memory history needs the verifier role.
var ErrVerifierRequired = errors.New("only a principal with the verifier role may do this")

// ErrReadonlyVerified: a readonly entry that is already verified can only be superseded
// by a new proposal. UpdateContextContent wraps it in a Conflict, so HTTP returns 409.
var ErrReadonlyVerified = errors.New("readonly entry is verified")

// IsOpenModeIdentity reports whether id is the open-mode identity, compared the way
// verification tallies compare agents (trimmed, case-insensitive). The identity is
// reserved: no token may be minted for it.
func IsOpenModeIdentity(id string) bool {
	return strings.EqualFold(strings.TrimSpace(id), OpenModeIdentity)
}

type ContextVerification struct {
	Agent   string `json:"agent"`
	Approve bool   `json:"approve"`
	Note    string `json:"note,omitempty"`
	At      string `json:"at"`
}

type ContextEntry struct {
	ID                    string                `json:"id"`
	WorkspaceID           string                `json:"workspace_id"`
	Title                 string                `json:"title"`
	Content               string                `json:"content"`
	Source                string                `json:"source"`     // proposing agent/actor
	Permission            string                `json:"permission"` // readonly | readwrite
	Status                string                `json:"status"`     // pending | verified | rejected
	Promoted              bool                  `json:"promoted"`   // visible in active shared context
	Verifications         []ContextVerification `json:"verifications"`
	RequiredVerifications int                   `json:"required_verifications"`
	// RequireVerification records that the proposal asked for peer verification
	// (require_verification:true), so an open-mode assertion never promotes it.
	RequireVerification bool `json:"require_verification,omitempty"`
	// VerificationMode is the trust basis of a promoted entry: peer_verified,
	// self_asserted_open_mode or single_agent. Empty while pending or rejected.
	VerificationMode string `json:"verification_mode"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
	// Paths the memory is ABOUT. PathHashes captures their content hash at the
	// moment the entry was promoted, so recall can detect drift: if a referenced
	// file changed since the memory was verified, the memory may be stale.
	Paths      []string          `json:"paths,omitempty"`
	PathHashes map[string]string `json:"path_hashes,omitempty"`
	// Scope is the derived memory scope (WS-29b: workspace, private, dir, run or
	// session). It is read from the stored entry and never from a request, so it is
	// a report field, not an argument. ScopeKey is the run, session or directory it
	// is confined to, empty for the workspace and private scopes.
	Scope    string `json:"scope,omitempty"`
	ScopeKey string `json:"scope_key,omitempty"`
	// SourceWorkspace and Applicability are set only on a recall's foreign shared
	// entries (WS-30e): the workspace the memory is stored in, and its standing in the
	// queried workspace (verified_here). A memory from the queried workspace's own store
	// carries neither, so a client can tell a borrowed row from a local one.
	SourceWorkspace string `json:"source_workspace,omitempty"`
	Applicability   string `json:"applicability,omitempty"`
	// SearchTokens is the precomputed, deduplicated relevance token set for
	// title+content, persisted at write time so recall ranks on it WITHOUT
	// re-tokenizing every entry's full content on every call (XM-PRO-010). Empty on
	// legacy entries → computed lazily.
	SearchTokens []string `json:"search_tokens,omitempty"`
	// ContentHash is a legacy transport field, never set.
	ContentHash string `json:"content_hash,omitempty"`
	// ContentDigest is the full SHA-256 of the served revision the metadata describes.
	// It is DERIVED: recall's trust binding compares loaded content against it, and it
	// is cleared before entries are returned.
	ContentDigest string `json:"content_digest,omitempty"`
	// Stale / StalePaths are computed at read time (drift-on-recall), never stored.
	Stale      bool     `json:"stale,omitempty"`
	StalePaths []string `json:"stale_paths,omitempty"`
	// Lifecycle state (WS-19A). Revision is the served revision, the base_revision an
	// edit compares against; PendingRevision is a proposed edit awaiting verification.
	// Lifecycle is omitted while active. Supersedes lists the entries this one replaces
	// once it is promoted; SupersededBy names the entry that replaced this one.
	Revision        int64    `json:"revision,omitempty"`
	PendingRevision int64    `json:"pending_revision,omitempty"`
	Lifecycle       string   `json:"lifecycle,omitempty"`
	Supersedes      []string `json:"supersedes,omitempty"`
	SupersededBy    string   `json:"superseded_by,omitempty"`
	InvalidatedAt   string   `json:"invalidated_at,omitempty"`
	ExpiresAt       string   `json:"expires_at,omitempty"`
	// ValidFrom and InvalidatedAt bound the memory's world-time interval, each with the
	// commit HEAD was at (PAR-PROV-02). NeedsReverify is the persisted drift flag
	// (PAR-PROV-03): StaleSince is when a change first hit an anchor, StaleAnchors the
	// anchors it hit ("kind:value"), StaleCommit the commit it was observed at.
	ValidFrom         string   `json:"valid_from,omitempty"`
	ValidFromCommit   string   `json:"valid_from_commit,omitempty"`
	InvalidatedCommit string   `json:"invalidated_commit,omitempty"`
	NeedsReverify     bool     `json:"needs_reverify,omitempty"`
	StaleSince        string   `json:"stale_since,omitempty"`
	StaleCommit       string   `json:"stale_commit,omitempty"`
	StaleAnchors      []string `json:"stale_anchors,omitempty"`
	// Diff is the line diff from the served revision to the pending revision a verify
	// voted on (PAR-GOV-05).
	Diff string `json:"diff,omitempty"`
	// Warnings reports input that was accepted but ignored, e.g. a malformed expiry.
	Warnings []string `json:"warnings,omitempty"`
	// Redactions reports the secrets removed from the write before it was stored
	// (PAR-SEC-04); nothing of a secret value is kept.
	Redactions *redact.Report `json:"redactions,omitempty"`
	// Kind, Topic and Tags classify the entry (PAR-GOV-09); recall filters on them.
	Kind  string   `json:"kind,omitempty"`
	Topic string   `json:"topic,omitempty"`
	Tags  []string `json:"tags,omitempty"`
	// Tier is core when the entry is in the core tier (WS-31); omitted when deferred.
	// Description is its one-line description, the deferred index's.
	Tier        string `json:"tier,omitempty"`
	Description string `json:"description,omitempty"`
	// Quarantine says why the entry is quarantined (WS-56): it derives from an untrusted
	// capture or a foreign import. A quarantined entry is served labeled and never pushed
	// into context unasked, and it cannot enter the core tier.
	Quarantine string `json:"quarantine,omitempty"`
	// InjectionFlags are the instruction patterns its title and content match
	// (injection.Scan), set wherever its text is returned.
	InjectionFlags []string `json:"injection_flags,omitempty"`
	// Recall labels (WS-20), set only on recall results: the rank state (served,
	// pending, superseded, expired), the trust (a verification mode, or unverified),
	// the peer approvals a pending entry still needs, the ranking signals when
	// explain=true, and whether the output budget cut the content.
	State            string        `json:"state,omitempty"`
	Trust            string        `json:"trust,omitempty"`
	VotesNeeded      *int          `json:"votes_needed,omitempty"`
	ScoreDetails     *ScoreDetails `json:"score_details,omitempty"`
	ContentTruncated bool          `json:"content_truncated,omitempty"`
	// RefsStale lists the memory's dangling references (PAR-RCL-09): the `references`
	// relations and prose entry ids that name an entry which is retired, replaced or gone,
	// each with a bounded set of candidates the caller may have meant. It is set only on
	// recall results, and only when at least one reference dangles.
	RefsStale []StaleRef `json:"refs_stale,omitempty"`
	// Propose report (WS-27), set only on a proposal's result: whether it created an
	// entry or corroborated a served one (DuplicateOf, with the count of principals that
	// restated it), the active entries it may duplicate or conflict with, the anchors
	// read from it, and the served entries it may be meant to supersede.
	Outcome string `json:"outcome,omitempty"`
	// OutcomeV2 is the typed mutation outcome (WS-N23): exactly one arm of the closed
	// union MutationOutcomes, on every governed-memory write result, including the ones
	// whose legacy Outcome is absent (an edit, a tier change, a vote that settled an
	// entry). It is additive: Outcome keeps its WS-27 meaning, and a client that does not
	// know the new member is unaffected. An unknown future arm is never success
	// (MutationOutcomeSucceeded).
	OutcomeV2 string `json:"outcome_v2,omitempty"`
	// RePropose reports a promotion refused because the evidence its approvals rested
	// on changed (WS-N21): the current fingerprint, the approvals to re-cast and, for
	// the entry's author, the paths and anchors that moved. Set only on that refusal.
	RePropose           *EvidenceDrift      `json:"re_propose,omitempty"`
	DuplicateOf         string              `json:"duplicate_of,omitempty"`
	Corroborations      int                 `json:"corroborations,omitempty"`
	PossibleDuplicates  []PossibleDuplicate `json:"possible_duplicates,omitempty"`
	PossibleConflicts   []MemoryConflict    `json:"possible_conflicts,omitempty"`
	Anchors             []MemoryAnchor      `json:"anchors,omitempty"`
	SuggestedSupersedes []string            `json:"suggested_supersedes,omitempty"`
	// Repeats counts how often the same principal restated this pending proposal (WS-N22),
	// 1 for the proposal itself. Set only on a propose result when the caller opted into
	// idempotency (the request's `idempotent`); a repeat returns the existing proposal
	// with the incremented count instead of writing a second entry. It contributes
	// nothing to quorum and never promotes.
	Repeats int `json:"repeats,omitempty"`
}

type ProposeContextRequest struct {
	Title      string   `json:"title"`
	Content    string   `json:"content"`
	Source     string   `json:"source"`
	Permission string   `json:"permission"`
	Paths      []string `json:"paths,omitempty"`
	// RequireVerification can only TIGHTEN the gate: true requires the multi-agent
	// threshold even in single-agent or open mode; false or nil uses the setting.
	RequireVerification *bool `json:"require_verification,omitempty"`
	// Claims are structured statements {subject, predicate, object} (PAR-GOV-10);
	// Relations are typed edges to existing memories (refines, contradicts, duplicates,
	// references).
	Claims    []MemoryClaim    `json:"claims,omitempty"`
	Relations []MemoryRelation `json:"relations,omitempty"`
	// Supersedes lists active entries this proposal replaces (PAR-GOV-04). Nothing
	// changes until the proposal is promoted; then every listed entry that is still
	// active becomes superseded in the same transaction, and is never deleted.
	Supersedes []string `json:"supersedes,omitempty"`
	// Expires hides the entry after a UTC date (inclusive, YYYY-MM-DD) or an RFC 3339
	// time (PAR-GOV-12). A malformed value fails open: no expiry, and a warning.
	Expires string `json:"expires,omitempty"`
	// Kind (one of MemoryKinds), Topic ("/"-separated) and Tags classify the entry.
	Kind  string   `json:"kind,omitempty"`
	Topic string   `json:"topic,omitempty"`
	Tags  []string `json:"tags,omitempty"`
	// Tier is core or deferred (the default) (WS-31). tier is a protected field of the
	// write policy: only a human approver proposes a core entry, and it must fit the core
	// budget. With remember(op=tier) it is the tier an existing entry moves to.
	Tier string `json:"tier,omitempty"`
	// Description is the one-line description the deferred index shows; remember reads
	// it from its own description field.
	Description string `json:"-"`
	// OpenMode is set by the HTTP layer, never decoded from a client, when the caller
	// is unauthenticated because no credentials are configured. The proposal is then
	// promoted at once as self_asserted_open_mode instead of waiting for a quorum that
	// a single identity can never form.
	OpenMode bool `json:"-"`
	// Scope, ScopeKey and Metadata are DECLARED AND IGNORED (WS-29b): they are the
	// caller's claim about the entry, and the stored scope comes from DeriveScoped, so
	// they reach no field below. They are declared so a payload naming them is accepted
	// by the decoder and dropped, rather than failing the whole request with "unknown
	// field". Visibility is the exception and is NOT ignored: it is the caller's request
	// for a narrower scope, and the derivation may still refuse it or narrow it further.
	Scope    string            `json:"scope,omitempty"`
	ScopeKey string            `json:"scope_key,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	// Visibility asks for private, dir, run or session scope ("" or workspace for the
	// default). It can only narrow: nothing here widens a memory beyond the workspace.
	Visibility string `json:"visibility,omitempty"`
	// Dir is the directory a dir-scoped memory is derived from, repo-relative and
	// confined to the workspace. RunID and SessionID name the run and session keys.
	Dir       string `json:"dir,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	// ValidFrom backdates the memory's world-time start (PAR-PROV-02): a fact that became
	// true before it was proposed sets when its interval opens, instead of the promotion
	// time. A UTC date or an RFC 3339 time; the store records it only when the entry is
	// promoted and never moves a start already set. Empty keeps the promotion's time.
	ValidFrom string `json:"valid_from,omitempty"`
	// Caller carries the writer's owner, kind and provenance (Remember sets it); Source
	// and OpenMode still decide the author.
	Caller ContextActor `json:"-"`
	// Idempotent opts a proposal into same-principal idempotency (WS-N22, OQ-N22's opt-in
	// default). A repeat of the same normalized content by the same principal in the same
	// workspace and scope returns the pending proposal already held, its repeats counter
	// incremented, instead of writing a second entry; nothing else changes. It defaults
	// off, so an existing client's remember call writes exactly what it did before.
	Idempotent bool `json:"idempotent,omitempty"`
}

// ContextActor is who writes to an entry. ID is recorded as its author or verifier.
// Admin may edit any entry's content; anyone else only an entry whose Source is exactly
// their ID. OpenMode marks a write made with no credentials configured (ID is then
// OpenModeIdentity): open mode is a property of each write, not of the entry.
type ContextActor struct {
	ID    string
	Admin bool
	// Approver holds the human-approver role: it may retract, restore and purge
	// directly, like an admin (PAR-GOV-06).
	Approver bool
	// Verifier holds the verifier role: it may cast verdicts, including the retract
	// verdict remember(op=retire) casts on promoted memory.
	Verifier bool
	OpenMode bool
	// Owner and Kind come from the principal's token (PAR-PROV-05); SessionID and CallID
	// from the transport. RunID and Evidence are the run and evidence handles the write
	// cites, set by bindProvenance once they are checked.
	Owner     string
	Kind      string
	SessionID string
	CallID    string
	RunID     string
	Evidence  []string
	// DelegatedBy names the parent principal that delegated this actor's token (WS-N13);
	// a delegated principal is a distinct identity, so a delegate's proposal and its
	// parent's proposal of the same content are two proposals, not one approval.
	DelegatedBy string
	// Approval labels a human approver's write with where it was made and whether an
	// agent process could have read the token (HumanApprovalLabel); "" otherwise.
	Approval string
	// Quarantine says why what this actor writes is quarantined (WS-56): it cites an
	// untrusted capture (bindProvenance), or an importer brings it in from outside the
	// workspace's store (injection.QuarantineForeignImport). "" when it is not.
	Quarantine string
}

// safeIDPattern rejects anything that could escape the data dir or be a path
// traversal: only alphanumerics, dash, underscore, dot (with ".." rejected).
var safeIDPattern = lazyre.New(`^[A-Za-z0-9_.-]+$`)

func validateSafeID(kind, id string) error {
	if id == "" || strings.Contains(id, "..") || strings.ContainsRune(id, 0) || !safeIDPattern.MatchString(id) {
		return fmt.Errorf("invalid %s id: %w", kind, ErrInvalidInput)
	}
	return nil
}

// contextDefaults returns (requireMultiAgent, threshold) from settings.
func contextDefaults(dataDir string) (bool, int) {
	settings, err := loadSettings(dataDir)
	if err != nil {
		return true, 2
	}
	require := true
	if settings.RequireMultiAgentVerification != nil {
		require = *settings.RequireMultiAgentVerification
	}
	threshold := settings.ContextVerificationThreshold
	if threshold <= 0 {
		threshold = 2
	}
	return require, threshold
}

// cleanPaths trims, drops empties, and de-duplicates referenced paths.
func cleanPaths(paths []string) []string {
	if out := govstore.CleanPaths(paths); len(out) > 0 {
		return out
	}
	return nil
}

// ProposeContext creates a pending context entry. It is promoted immediately, on the
// proposer's own assertion, in single-agent mode (the operator setting) and in open
// mode (req.OpenMode), unless the request explicitly asks for peer verification.
//
// Before anything is written the proposal is reviewed (WS-27): an exact restatement of
// served memory corroborates that entry instead of adding one (Outcome corroborated,
// DuplicateOf), and otherwise the entry is created with the possible duplicates and
// conflict candidates the review found, the anchors read from it, and the served
// entries it may be meant to supersede. A created entry must fit the principal's
// pending quota and the workspace's active-memory envelope.
func ProposeContext(dataDir, workspaceID string, req ProposeContextRequest) (*ContextEntry, error) {
	return ProposeContextWithContext(context.Background(), dataDir, workspaceID, req)
}

// ProposeContextWithContext is ProposeContext for a caller that has a request context:
// reqCtx bounds the wait for the workspace's governance write lease (a disconnected
// client stops waiting), never the write itself once the lease is granted.
func ProposeContextWithContext(reqCtx context.Context, dataDir, workspaceID string, req ProposeContextRequest) (*ContextEntry, error) {
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	if err := validateSafeID("workspace", workspaceID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Content) == "" {
		return nil, fmt.Errorf("content is required: %w", ErrInvalidInput)
	}
	declared, err := confineAnchorPaths(dataDir, workspaceID, cleanPaths(req.Paths))
	if err != nil {
		return nil, err
	}
	declared = cleanPaths(declared)
	supersedes, err := cleanSupersedes(req.Supersedes)
	if err != nil {
		return nil, err
	}
	claims, err := cleanClaims(req.Claims)
	if err != nil {
		return nil, err
	}
	relations, err := cleanRelations(req.Relations)
	if err != nil {
		return nil, err
	}
	if req.Kind != "" && !slices.Contains(MemoryKinds, req.Kind) {
		return nil, fmt.Errorf("kind %q is not one of %s: %w", req.Kind, strings.Join(MemoryKinds, ", "), ErrInvalidInput)
	}
	tier, err := normalizeTier(req.Tier)
	if err != nil {
		return nil, err
	}
	expiresAt, expiresOK := parseExpiry(req.Expires)
	// valid_from backdates the interval start (PAR-PROV-02). A malformed value fails the
	// write by name rather than falling back to the promotion time, which would silently
	// record a different world time than the caller asserted.
	validFrom, err := parseValidFrom(req.ValidFrom)
	if err != nil {
		return nil, err
	}
	permission := strings.ToLower(strings.TrimSpace(req.Permission))
	if permission != "readwrite" {
		permission = "readonly" // default to the safest permission
	}
	policy, err := LoadMemoryPolicy(dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	description := strings.TrimSpace(req.Description)
	writer := req.Caller
	writer.OpenMode = writer.OpenMode || req.OpenMode // open mode has no human approver
	if err := policy.enforce(memoryWrite{Proposal: true, Title: req.Title, Content: req.Content, Description: description,
		Kind: req.Kind, Topic: normalizeTopic(req.Topic), Paths: declared, Tier: tier, Permission: permission,
		Expires: strings.TrimSpace(req.Expires), Supersedes: supersedes}, writer); err != nil {
		return nil, err
	}
	requireMulti, threshold := contextDefaults(dataDir)
	// A per-request override may only TIGHTEN the gate (force multi-agent ON),
	// never loosen it. Otherwise an untrusted proposer could pass
	// require_verification:false to self-promote and poison the shared context
	// that gets injected into every agent run. Single-agent mode is an operator
	// SETTING (require_multi_agent_verification), not a per-request choice.
	tighten := req.RequireVerification != nil && *req.RequireVerification
	if tighten {
		requireMulti = true
	}
	source := fallbackString(strings.TrimSpace(req.Source), "unknown")
	if req.OpenMode {
		source = OpenModeIdentity
	}

	ctx := context.Background()
	root := contextRoot(dataDir, workspaceID)
	caller := req.Caller
	caller.ID, caller.OpenMode = source, req.OpenMode
	actor := caller.storeActor(root)
	title := strings.TrimSpace(req.Title)
	// read outside the transaction: resolving identifiers asks the core worker
	extracted, warnings := proposalAnchors(ctx, root, workspaceID, title+"\n"+req.Content, declared)
	// The scope is DERIVED here, before the review, and it is the only place it is
	// derived (WS-29b): Scope, ScopeKey and Metadata on the request are declared and
	// ignored, so they reach no field below. Deriving it first also means an invalid
	// visibility is refused before anything is written, and the review compares this
	// proposal against entries of ITS OWN scope rather than the workspace's, so a
	// private restatement corroborates a private entry instead of a workspace one.
	scoped, err := DeriveScoped(ScopeRequest{
		Visibility: req.Visibility, Dir: req.Dir, RunID: req.RunID, SessionID: req.SessionID,
	}, caller)
	if err != nil {
		return nil, err
	}
	// A run or session scope key is ASSERTED by the caller, and two principals can hold
	// the same run id, so which principals may name one is an operator setting and its
	// default trusts nobody (owner decision 2026-10-03). The check runs after the
	// derivation so a workspace-scoped write with a provenance run id is untouched, and
	// a refusal is audited so the operator sees an agent reaching for another run
	// (round 3, r3-3).
	if err := checkRunKeyTrust(dataDir, workspaceID, source, scoped); err != nil {
		return nil, err
	}
	review := reviewInput{workspaceID: workspaceID, scope: scoped.Scope, scopeKey: scoped.Key, author: source,
		content: req.Content, declared: declared, anchors: extracted,
		claims: claims, intent: len(supersedes)+len(claims)+len(relations) > 0, quarantine: caller.Quarantine,
		kind: req.Kind, topic: normalizeTopic(req.Topic), tags: cleanPaths(req.Tags), expires: strings.TrimSpace(req.Expires),
		tier: tier, validFrom: validFrom, reviewer: caller.Verifier || caller.Approver}
	quota := currentMemoryQuota()
	var out ContextEntry
	var promoted bool
	// repeated is set on the idempotent repeat path (WS-N22): it wrote no new entry, so
	// the report's propose event and supersession baseline work below must not run.
	var repeated bool
	err = governanceUpdate(reqCtx, dataDir, workspaceID, func(tx govstore.Tx) error {
		// A replacement removes what it supersedes, so it passes the strictest gate
		// among them: an entry that needs peers is never superseded on one word.
		supersededGate := 0
		for _, id := range supersedes {
			_, old, err := loadEntryTx(ctx, tx, workspaceID, id)
			if err != nil {
				return err
			}
			// retiring core memory by replacement is a tier change: a human approver's
			if old.Tier == govstore.TierCore && !isHumanApproverActor(writer) {
				return &MemoryPolicyError{Violations: []MemoryPolicyViolation{{Field: "supersedes", Rule: RuleProtectedField,
					Limit: "human_approver", Actual: "supersedes core entry " + id}}}
			}
			supersededGate = max(supersededGate, old.RequiredVerifications)
		}
		rv, err := reviewProposal(ctx, tx, review)
		if err != nil {
			return err
		}
		if rv.corroborate != "" {
			out, err = corroborateEntry(ctx, tx, workspaceID, rv.corroborate, actor)
			out.PossibleDuplicates = rv.duplicates
			return err
		}
		// Same-principal idempotency (WS-N22, OQ-N22's opt-in default): when the caller
		// opted in and this is a bare restatement (no supersedes, claims or relations to
		// state intent), a pending proposal this principal already holds of the same
		// normalized content in the same workspace and scope is returned with its repeats
		// counter incremented instead of writing a second entry. It runs after the
		// corroboration check, so an exact restatement of SERVED memory still corroborates
		// it; only a repeat of the principal's own PENDING proposal folds. Nothing here
		// adds a vote or reaches quorum.
		if req.Idempotent && len(supersedes)+len(claims)+len(relations) == 0 {
			existing, _, ok, err := tx.PendingProposalByKey(ctx, govstore.ProposalKeyQuery{
				WorkspaceID: workspaceID, Principal: source, Scope: scoped.Scope, ScopeKey: scoped.Key,
				ExactKey: proposalExactKey(workspaceID, req.Content),
			})
			if err != nil {
				return err
			}
			if ok {
				out, err = repeatProposal(ctx, tx, workspaceID, existing, source)
				if err != nil {
					return err
				}
				out.PossibleDuplicates = rv.duplicates
				repeated = true
				return nil
			}
		}
		if tier == govstore.TierCore {
			if err := checkCoreBudget(ctx, tx, policy, workspaceID, "", memoryChars(title, req.Content)); err != nil {
				return err
			}
		}
		peersOnly := tighten || supersededGate > 1
		// selfNote, when set, promotes the entry on the proposer's own assertion.
		selfNote := selfAssertion(req.OpenMode, peersOnly, requireMulti)
		if err := quota.check(ctx, tx, workspaceID, source, selfNote == ""); err != nil {
			return err
		}
		required := max(threshold, supersededGate)
		if selfNote != "" {
			required = 1
		}
		e, err := tx.InsertEntry(ctx, govstore.NewEntry{
			ID:          "ctx_" + hashID(workspaceID, req.Title, req.Content+nowUTC())[:12],
			WorkspaceID: workspaceID, Title: title, Content: req.Content, Permission: permission,
			RequiredVerifications: required, RequireVerification: peersOnly,
			Paths: declared, Anchors: extracted, SearchTokens: memoryTokenList(title + " " + req.Content),
			ExpiresAt: expiresAt, Metadata: proposalMetadata(supersedes, caller.Quarantine, validFrom),
			Kind: req.Kind, Topic: normalizeTopic(req.Topic), Tags: cleanPaths(req.Tags), Tier: tier, Description: description,
			Scope: scoped.Scope, ScopeKey: scoped.Key,
		}, actor)
		if err != nil {
			return err
		}
		stored, err := recordClaims(ctx, tx, e.ID, claims, actor)
		if err != nil {
			return err
		}
		if err := recordRelations(ctx, tx, workspaceID, e.ID, relations, actor); err != nil {
			return err
		}
		if selfNote != "" {
			// single-agent or open mode: the proposer's own assertion promotes it. The
			// assertion binds to the evidence it rests on like any approval (WS-N21).
			assertion := govstore.VoteInput{EntryID: e.ID, Verdict: govstore.VerdictApprove, Note: selfNote}
			if err := stampApprovalEvidence(ctx, tx, root, e.ID, e.Revision, &assertion); err != nil {
				return err
			}
			if _, err := tx.RecordVote(ctx, assertion, actor); err != nil {
				return err
			}
		}
		if out, promoted, err = settleEntry(ctx, tx, workspaceID, e.ID, threshold, root, actor); err != nil {
			return err
		}
		return rv.report(ctx, tx, &out, req.Content, stored, supersedes)
	})
	if err != nil {
		return nil, err
	}
	// A created proposal that opted into idempotency reports its starting count of 1, so a
	// client can tell "one proposal, no repeats" from "not counted"; a non-idempotent
	// proposal reports no repeats field at all, as it did before this option existed.
	if req.Idempotent && !repeated && out.Outcome == OutcomeCreated {
		out.Repeats = 1
	}
	if out.Outcome == OutcomeCreated && !repeated {
		out.Content = req.Content
	}
	// The typed outcome mirrors the legacy one on a proposal (WS-N23): created and
	// corroborated are the same arm in both vocabularies.
	out.OutcomeV2 = out.Outcome
	if !repeated {
		out.Warnings = append(out.Warnings, warnings...)
		if !expiresOK {
			out.Warnings = append(out.Warnings, fmt.Sprintf("expires %q is not a date or RFC 3339 time; no expiry set", req.Expires))
		}
	}
	if promoted {
		afterBaseline(dataDir, workspaceID, out)
	}
	return &out, nil
}

// report fills a created entry's propose report: its anchors with their fan-out, its
// possible duplicates and conflicts, and the served entries it may supersede.
func (rv *proposalReview) report(ctx context.Context, r govstore.Reader, out *ContextEntry, content string,
	claims []govstore.Claim, supersedes []string) error {
	anchors, err := r.AnchorsFor(ctx, []string{out.ID})
	if err != nil {
		return err
	}
	e, err := r.GetEntry(ctx, out.ID)
	if err != nil {
		return err
	}
	if out.Anchors, err = anchorsWithFanout(ctx, r, e, anchors[out.ID], rv.reviewer); err != nil {
		return err
	}
	view := *out
	view.Content = content
	self := newConflictSide(view, claims, anchorRefs(anchors[out.ID]))
	out.Outcome, out.PossibleDuplicates = OutcomeCreated, rv.duplicates
	out.PossibleConflicts, out.SuggestedSupersedes = rv.conflictsWith(self, supersedes)
	out.Warnings = append(out.Warnings, rv.notes...)
	return nil
}

// corroborateEntry records actor restating the served entry id and returns it with its
// content, labeled corroborated.
func corroborateEntry(ctx context.Context, tx govstore.Tx, workspaceID, id string, actor govstore.Actor) (ContextEntry, error) {
	if _, _, err := tx.Corroborate(ctx, id, actor); err != nil {
		return ContextEntry{}, err
	}
	all, err := tx.Corroborations(ctx, id)
	if err != nil {
		return ContextEntry{}, err
	}
	_, ce, err := loadEntryTx(ctx, tx, workspaceID, id)
	if err != nil {
		return ContextEntry{}, err
	}
	withContent, _, err := attachContent(ctx, tx, []ContextEntry{ce})
	if err != nil || len(withContent) == 0 {
		return ContextEntry{}, cmp.Or(err, fmt.Errorf("entry %s: content withheld", id))
	}
	out := withContent[0]
	out.Outcome, out.DuplicateOf, out.Corroborations = OutcomeCorroborated, id, len(all)
	return out, nil
}

// proposalExactKey is a proposal's idempotency exact key (WS-N22): the same dedupe exact
// key the store's dedupe postings hash, so two texts that differ only in case or
// whitespace fold together and one principal's repeat of a proposal finds it.
func proposalExactKey(workspaceID, content string) int64 {
	return dedupe.KeysOf(workspaceID, dedupe.NewProfile(content)).Exact
}

// repeatProposal counts one same-principal repeat of a pending proposal (WS-N22): it
// increments the store's repeats counter, then returns the existing proposal with its new
// count and its content, labeled created (it is still the one proposal). It records no
// vote, revision or quorum contribution; a repeat is a restatement, not an approval.
func repeatProposal(ctx context.Context, tx govstore.Tx, workspaceID, id, principal string) (ContextEntry, error) {
	e, repeats, err := tx.RepeatPending(ctx, id, principal)
	if err != nil {
		return ContextEntry{}, err
	}
	if e.Promoted {
		// RepeatPending refuses a proposal that promoted before the increment; this is the
		// belt to its braces, so a repeat never reports a served entry as pending.
		return ContextEntry{}, fmt.Errorf("entry %s: %w", id, ErrInvalidInput)
	}
	_, ce, err := loadEntryTx(ctx, tx, workspaceID, id)
	if err != nil {
		return ContextEntry{}, err
	}
	withContent, _, err := attachContent(ctx, tx, []ContextEntry{ce})
	if err != nil || len(withContent) == 0 {
		return ContextEntry{}, cmp.Or(err, fmt.Errorf("entry %s: content withheld", id))
	}
	out := withContent[0]
	out.Outcome, out.Repeats = OutcomeCreated, repeats
	return out, nil
}

// Write quotas (WS-27 critic correction): a principal's pending proposals per workspace,
// and a workspace's active memories. Both are counted in the store, in the transaction
// that would add the entry. XMUSTARD_MEMORY_PENDING_QUOTA and
// XMUSTARD_MEMORY_ACTIVE_ENVELOPE override them; a value that is not a positive integer
// keeps the default.
const (
	defaultPendingQuota   = 500
	defaultActiveEnvelope = 100_000
)

type memoryQuota struct{ pending, active int }

func currentMemoryQuota() memoryQuota {
	return memoryQuota{pending: positiveEnv("XMUSTARD_MEMORY_PENDING_QUOTA", defaultPendingQuota),
		active: positiveEnv("XMUSTARD_MEMORY_ACTIVE_ENVELOPE", defaultActiveEnvelope)}
}

func positiveEnv(name string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name))); err == nil && n > 0 {
		return n
	}
	return def
}

// check refuses a new entry past the envelope, and a new pending entry past the
// principal's quota. A corroboration adds no entry and is never refused.
func (q memoryQuota) check(ctx context.Context, r govstore.Reader, workspaceID, principal string, pending bool) error {
	c, err := r.MemoryCounts(ctx, workspaceID, principal)
	if err != nil {
		return err
	}
	if c.Active >= q.active {
		return Conflict(fmt.Sprintf("workspace %s holds %d active memories, its envelope (XMUSTARD_MEMORY_ACTIVE_ENVELOPE); "+
			"retire, merge or supersede memories first", workspaceID, c.Active))
	}
	if pending && c.Pending >= q.pending {
		return Conflict(fmt.Sprintf("%s has %d pending proposals in workspace %s, its quota (XMUSTARD_MEMORY_PENDING_QUOTA); "+
			"wait for them to be verified, or retire some", principal, c.Pending, workspaceID))
	}
	return nil
}

// MemoryKinds are the kinds a memory may declare (PAR-GOV-09).
var MemoryKinds = []string{"project_knowledge", "decision", "constraint", "workflow", "procedure", "gotcha",
	"measurement", "convention", "handoff", "candidate", "maintenance"}

// selfAssertion is the note of the author's own approval that promotes a write at once,
// or "" when the write waits for peers. Open mode (no credentials, so a peer quorum can
// never form) and single-agent mode (the operator's setting) self-assert unless the
// entry asked for peer verification.
func selfAssertion(openMode, requirePeers, requireMulti bool) string {
	switch {
	case requirePeers:
		return ""
	case openMode:
		return "open mode: self-asserted (no authentication configured)"
	case !requireMulti:
		return "single-agent mode"
	}
	return ""
}

// maxSupersedes bounds how many entries one proposal may replace.
const maxSupersedes = 16

// supersedesKey is the entry metadata key that holds a proposal's pending supersession
// until promotion applies it.
const supersedesKey = "supersedes"

func cleanSupersedes(ids []string) ([]string, error) {
	out := cleanPaths(ids) // trimmed, non-empty, de-duplicated, order kept
	if len(out) > maxSupersedes {
		return nil, fmt.Errorf("supersedes lists more than %d entries: %w", maxSupersedes, ErrInvalidInput)
	}
	for _, id := range out {
		if err := validateSafeID("entry", id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// validFromKey is the entry metadata key that carries a proposal's requested world-time
// start until it is promoted (remember(valid_from), PAR-PROV-02): the store records the
// start only on the promotion transition, which may be a later verify's, so the value
// waits here rather than landing on a pending row.
const validFromKey = "valid_from"

// proposalMetadata is a proposal's entry metadata: its pending supersession, its
// requested interval start and its quarantine, when it has them.
func proposalMetadata(supersedes []string, quarantine, validFrom string) map[string]string {
	meta := map[string]string{}
	if len(supersedes) > 0 {
		meta[supersedesKey] = strings.Join(supersedes, ",")
	}
	if validFrom != "" {
		meta[validFromKey] = validFrom
	}
	if quarantine != "" {
		meta[govstore.MetaQuarantine] = quarantine
	}
	return meta
}

// markQuarantined marks e quarantined for why, keeping its classification. An entry
// already quarantined keeps its first reason; an empty why changes nothing.
func markQuarantined(ctx context.Context, tx govstore.Tx, e govstore.Entry, why string, actor govstore.Actor) error {
	if why == "" || e.Metadata[govstore.MetaQuarantine] != "" {
		return nil
	}
	meta := maps.Clone(e.Metadata)
	if meta == nil {
		meta = map[string]string{}
	}
	meta[govstore.MetaQuarantine] = why
	_, err := tx.SetClassification(ctx, e.ID, govstore.Classification{Kind: e.Kind, Topic: e.Topic, Tags: e.Tags, Metadata: meta}, actor)
	return err
}

// pendingSupersedes is the supersession a proposal still waits to apply.
func pendingSupersedes(e govstore.Entry) []string {
	if v := e.Metadata[supersedesKey]; v != "" {
		return strings.Split(v, ",")
	}
	return nil
}

// applySupersession runs when e is promoted: every entry it names that is still active
// becomes superseded by it, atomically with the promotion, and the pending intent is
// cleared so a later restore of an old entry is not undone by the next vote.
//
// The entry e replaces must be one e's own scope and author admit. The supersedes list
// is a payload field, so without this check a caller could name another principal's
// private entry and the report would both retire it and name it back (WS-29b, round 3,
// r3-6: a report that names a private entry is a disclosure of the same class as r3-1).
func applySupersession(ctx context.Context, tx govstore.Tx, e govstore.Entry, actor govstore.Actor) error {
	olds := pendingSupersedes(e)
	if len(olds) == 0 {
		return nil
	}
	req := ScopeRequest{RunID: e.ScopeKey, SessionID: e.ScopeKey}
	if e.Scope == ScopeDir {
		req.Dir = e.ScopeKey
	}
	var live []string
	for _, id := range olds {
		old, err := tx.GetEntry(ctx, id)
		if err != nil {
			return err
		}
		if old.WorkspaceID != e.WorkspaceID || old.Lifecycle != govstore.LifecycleActive {
			continue
		}
		if !ScopesVisible(old.Scope, old.ScopeKey, old.Source, e.Source, req) {
			return fmt.Errorf("%w: supersedes %s is not a memory this principal may replace", ErrInvalidInput, id)
		}
		live = append(live, id)
	}
	if len(live) > 0 {
		if err := tx.Supersede(ctx, govstore.SupersedeInput{NewID: e.ID, OldIDs: live,
			Reason: "superseded by promoted entry " + e.ID}, actor); err != nil {
			return err
		}
	}
	meta := maps.Clone(e.Metadata)
	delete(meta, supersedesKey)
	_, err := tx.SetClassification(ctx, e.ID, govstore.Classification{Kind: e.Kind, Topic: e.Topic, Tags: e.Tags, Metadata: meta}, actor)
	return err
}

// parseExpiry reads an expiry: a UTC date is inclusive (hidden from the next midnight
// UTC), an RFC 3339 time is exact. ok is false for a malformed value, which fails open
// to no expiry (PAR-GOV-12).
func parseExpiry(s string) (expiresAt string, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", true
	}
	if d, err := time.Parse(time.DateOnly, s); err == nil {
		return d.AddDate(0, 0, 1).UTC().Format(time.RFC3339), true
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339Nano), true
	}
	return "", false
}

// parseValidFrom reads the world-time start a proposal asks for (PAR-PROV-02): a UTC
// date (opening that midnight UTC) or an RFC 3339 time. ok is false for a malformed
// value, which fails the write by name (unlike a malformed expiry, which fails open):
// a wrong interval start changes which as_of points find the memory.
func parseValidFrom(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if d, err := time.Parse(time.DateOnly, s); err == nil {
		return d.UTC().Format(time.RFC3339Nano), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339Nano), nil
	}
	return "", fmt.Errorf("valid_from %q is not a date or RFC 3339 time: %w", s, ErrInvalidInput)
}

// RememberRequest is one remember write. Op selects it: propose (the default), supersede
// (a proposal that must name Supersedes), edit (a focused edit of EntryID, see
// EditRequest), retire (see RetireContext), restore (see RestoreContext) or tier (move
// EntryID to Tier, see SetMemoryTier). Reason is required by all but propose and
// supersede.
type RememberRequest struct {
	ProposeContextRequest
	Op           string  `json:"op,omitempty"`
	EntryID      string  `json:"entry_id,omitempty"`
	BaseRevision int64   `json:"base_revision,omitempty"`
	Reason       string  `json:"reason,omitempty"`
	OldString    string  `json:"old_string,omitempty"`
	NewString    string  `json:"new_string,omitempty"`
	Description  *string `json:"description,omitempty"`
	// Evidence and RunID bind the write to the evidence handles and the run it was
	// derived from (PAR-PROV-04); both are checked before anything is written.
	Evidence []string `json:"evidence,omitempty"`
	RunID    string   `json:"run_id,omitempty"`
	// JobID and Decision answer a consolidation job (op=job, WS-32a): the job the agent is
	// answering and what it concluded about that job's candidates.
	JobID    string `json:"job_id,omitempty"`
	Decision string `json:"decision,omitempty"`
	// SessionID is the session a handoff capsule (kind handoff) is stored under: an
	// execution key, or the id of an MCP session (HandoffSessionKey).
	SessionID string `json:"session_id,omitempty"`
	// ScopeRunID and ScopeSessionID are the SCOPE keys, which are not the provenance
	// keys above and are named separately so the decoder cannot shadow one with the
	// other. Go's JSON decoder takes the shallower field, so a body carrying both
	// `run_id` and `scope_run_id` fills provenance and scope independently; without
	// these, an HTTP remember with visibility=run was REFUSED because the outer
	// provenance run_id populated and the embedded scope key stayed empty
	// (round 3, r3-2: round 1's fix copied the provenance key across and round 2
	// proved that wrong, so the two need separate names rather than one field).
	ScopeRunID     string `json:"scope_run_id,omitempty"`
	ScopeSessionID string `json:"scope_session_id,omitempty"`
	// ScopeDir is the directory a dir-scoped memory is derived from, repo-relative and
	// confined to the workspace. `dir` is unambiguous over HTTP (no provenance field
	// shadows it), and scope_dir names it explicitly for a caller that sends both.
	ScopeDir string `json:"scope_dir,omitempty"`
}

// rememberOps dispatches remember's ops. ctx is the caller's request context; the
// proposal ops pass it on to bound their wait for the write lease.
var rememberOps = map[string]func(ctx context.Context, dataDir, workspaceID string, req RememberRequest, actor ContextActor) (*ContextEntry, error){
	"propose": func(ctx context.Context, dataDir, workspaceID string, req RememberRequest, _ ContextActor) (*ContextEntry, error) {
		return ProposeContextWithContext(ctx, dataDir, workspaceID, req.proposal())
	},
	"supersede": func(ctx context.Context, dataDir, workspaceID string, req RememberRequest, _ ContextActor) (*ContextEntry, error) {
		if len(req.Supersedes) == 0 {
			return nil, fmt.Errorf("op supersede needs supersedes: %w", ErrInvalidInput)
		}
		return ProposeContextWithContext(ctx, dataDir, workspaceID, req.proposal())
	},
	"tier": func(_ context.Context, dataDir, workspaceID string, req RememberRequest, actor ContextActor) (*ContextEntry, error) {
		return SetMemoryTier(dataDir, workspaceID, req.EntryID, req.Tier, req.Reason, actor)
	},
	"edit": func(_ context.Context, dataDir, workspaceID string, req RememberRequest, actor ContextActor) (*ContextEntry, error) {
		return EditContext(dataDir, workspaceID, req.EntryID, EditRequest{
			BaseRevision: req.BaseRevision, Reason: req.Reason, OldString: req.OldString, NewString: req.NewString,
			Content: req.Content, Description: req.Description, Expires: req.Expires,
		}, actor)
	},
	"retire": func(_ context.Context, dataDir, workspaceID string, req RememberRequest, actor ContextActor) (*ContextEntry, error) {
		return RetireContext(dataDir, workspaceID, req.EntryID, req.Reason, actor)
	},
	"restore": func(_ context.Context, dataDir, workspaceID string, req RememberRequest, actor ContextActor) (*ContextEntry, error) {
		return RestoreContext(dataDir, workspaceID, req.EntryID, req.Reason, actor)
	},
}

// proposal is the proposal a propose or supersede op makes: the request with its
// one-line description and its SCOPE keys. The outer RunID and SessionID are
// PROVENANCE: they name the run or session a write came from and are recorded on the
// entry either way, so they are not the scope keys. The scope keys arrive on their own
// fields (scope_run_id, scope_session_id, scope_dir) and overwrite the proposal's own
// narrowing keys only when they are set, so an in-process caller that fills the proposal
// directly still derives the scope it asked for.
func (req RememberRequest) proposal() ProposeContextRequest {
	p := req.ProposeContextRequest
	p.Description = derefStr(req.Description)
	if req.ScopeRunID != "" {
		p.RunID = req.ScopeRunID
	}
	if req.ScopeSessionID != "" {
		p.SessionID = req.ScopeSessionID
	}
	if req.ScopeDir != "" {
		p.Dir = req.ScopeDir
	}
	return p
}

// NormalizeRememberOp is the op Remember runs for raw: trimmed, lower case, propose
// when blank. An unknown op is invalid input. RememberOpJob is routed before Remember
// (AnswerJob answers a job and rewrites the proposal op), so it is named separately here
// rather than accepted: a caller that reaches Remember with "job" skipped that route.
const RememberOpJob = "job"

func NormalizeRememberOp(raw string) (string, error) {
	op := fallbackString(strings.ToLower(strings.TrimSpace(raw)), "propose")
	if _, ok := rememberOps[op]; !ok {
		return "", fmt.Errorf("op %q is not propose, supersede, edit, retire, restore or tier: %w", raw, ErrInvalidInput)
	}
	return op, nil
}

// Remember runs one remember write as actor, who is always the author: a proposal is
// attributed to actor, never to a Source in the request. The evidence and run the write
// cites are checked and bound to it first, and secrets are redacted from every text
// field that is stored (old_string only locates stored text and is never stored).
func Remember(dataDir, workspaceID string, req RememberRequest, actor ContextActor) (*ContextEntry, error) {
	return RememberWithContext(context.Background(), dataDir, workspaceID, req, actor)
}

// RememberWithContext is Remember for a caller that has a request context (an HTTP or
// MCP request): a proposal's wait for the governance write lease ends when it does.
func RememberWithContext(ctx context.Context, dataDir, workspaceID string, req RememberRequest, actor ContextActor) (*ContextEntry, error) {
	op, err := NormalizeRememberOp(req.Op)
	if err != nil {
		return nil, err
	}
	run := rememberOps[op]
	if err := validateSafeID("workspace", workspaceID); err != nil {
		return nil, err
	}
	actor, err = bindProvenance(dataDir, workspaceID, actor, req.Evidence, req.RunID)
	if err != nil {
		return nil, err
	}
	var red ingestRedaction
	red.scrub(&req.Title, &req.Content, &req.NewString, &req.Reason)
	req.Description = red.scrubOptional(req.Description)
	// claims are stored, and quoted in conflict reasons other principals read
	req.Claims = slices.Clone(req.Claims)
	for i := range req.Claims {
		red.scrub(&req.Claims[i].Subject, &req.Claims[i].Object)
	}
	req.Source, req.OpenMode, req.Caller = actor.ID, actor.OpenMode, actor
	out, err := run(ctx, dataDir, workspaceID, req, actor)
	if err != nil {
		return nil, err
	}
	red.annotate(out)
	flagInstructions(out, append([]string{req.Title, derefStr(req.Description), req.Content, req.NewString}, claimTexts(req.Claims)...)...)
	return out, nil
}

// flagInstructions reports on a written entry the instruction patterns the text it
// stored matches (WS-56). The write is kept: the text is served labeled on recall and
// is never pushed into context unasked.
func flagInstructions(e *ContextEntry, text ...string) {
	rep := injection.Scan(text...)
	if e == nil || rep.Clean() {
		return
	}
	e.InjectionFlags = rep.Flags
	e.Warnings = append(e.Warnings, fmt.Sprintf("the text matches instruction patterns (%s): recall serves it labeled "+
		"with injection_flags, and hooks and the core tier never inject it", strings.Join(rep.Flags, ", ")))
}
