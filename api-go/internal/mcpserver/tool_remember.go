package mcpserver

import (
	"encoding/json"
	"strconv"
	"strings"
)

// memoryKinds mirrors workspaceops.MemoryKinds (a test keeps them equal).
var memoryKinds = []string{"project_knowledge", "decision", "constraint", "workflow", "procedure", "gotcha",
	"measurement", "convention", "handoff", "candidate", "maintenance"}

// maxRevision bounds revision arguments; real revisions are small counters.
const maxRevision = 1 << 30

// maxSessionKey bounds a session_id naming a session row (an execution key).
const maxSessionKey = 200

// maxJobDecision bounds the decision recorded on an answered consolidation job. It matches
// the verify note's bound: a decision is a verdict in prose, and a verdict long enough to
// need a document belongs in the evidence it cites.
const maxJobDecision = maxVerifyNote

var rememberTool = &Tool{
	Name:        "remember",
	Description: "Propose a durable memory (fact/decision/gotcha); pending until enough distinct agents verify it (open mode: promoted at once as self_asserted_open_mode). Pass content; optional title, paths (comma-separated files it is about, so recall flags it stale when they change).",
	Args: []Arg{
		workspaceArg,
		{Name: "content", Type: typeString, Desc: "the memory text to propose"},
		{Name: "title", Type: typeString, Desc: "short title"},
		{Name: "paths", Type: typeString, Desc: "comma-separated repo-relative files the memory is about"},
	},
	// Lifecycle writes (WS-19A): accepted on every call, listed only in the full schema
	// profile, documented at DocsURI.
	Advanced: []Arg{
		{Name: "op", Type: typeString, Enum: []string{"propose", "supersede", "edit", "retire", "restore", "tier", "job"},
			Desc: "default propose"},
		{Name: "entry_id", Type: typeString, Desc: "target of edit/retire/restore/tier"},
		{Name: "base_revision", Type: typeInteger, Min: 1, Max: maxRevision, Desc: "edit: revision read (CAS)"},
		{Name: "reason", Type: typeString, MaxLen: maxVerifyNote, Desc: "required unless proposing"},
		{Name: "old_string", Type: typeString, Desc: "edit: text to replace once"},
		{Name: "new_string", Type: typeString, Desc: "edit: replacement, or appended"},
		{Name: "description", Type: typeString, Desc: "one-line description (deferred index)"},
		{Name: "supersedes", Type: typeString, List: true, MaxLen: 1024, Desc: "entries this replaces"},
		{Name: "expires", Type: typeString, Desc: "last UTC date served (YYYY-MM-DD)"},
		{Name: "valid_from", Type: typeString, MaxLen: 64, Desc: "when the fact became true (date or RFC 3339 time)"},
		// Provenance (WS-19B): checked before the write.
		{Name: "evidence", Type: typeString, List: true, MaxLen: 1024, Desc: "evidence handles it rests on"},
		{Name: "run_id", Type: typeString, Desc: "run it came from"},
		// Classification (WS-20): what recall's kind, topic and tags filters match.
		{Name: "kind", Type: typeString, Enum: memoryKinds},
		{Name: "topic", Type: typeString, Desc: "a/b/c"},
		{Name: "tags", Type: typeString, List: true, MaxLen: 1024},
		// Handoff capsules (WS-33): the session a kind=handoff capsule is stored under.
		{Name: "session_id", Type: typeString, MaxLen: maxSessionKey},
		// Structured claims and typed relations (WS-27).
		{Name: "claims", Type: typeString, MaxLen: 4096},
		{Name: "relations", Type: typeString, List: true, MaxLen: 1024},
		// Tiers (WS-31): core is pushed into every session; a protected field.
		{Name: "tier", Type: typeString, Enum: []string{"core", "deferred"}, Desc: "core needs a human approver"},
		// Consolidation jobs (WS-32a, PAR-GOV-13): op=job answers a question ground listed under
		// consolidation_jobs; the write it implies is proposed like any other and still waits for
		// a distinct verifier.
		{Name: "job_id", Type: typeString, Desc: "op=job: the job answered"},
		{Name: "decision", Type: typeString, MaxLen: maxJobDecision, Desc: "op=job: what you concluded"},
		// Same-principal idempotency (WS-N22, opt-in): a repeat of the same normalized
		// content returns the pending proposal already held, its repeats incremented,
		// instead of a second entry. Off by default, so an existing call writes what it did.
		{Name: "idempotent", Type: typeBoolean, Desc: "a repeat of the same content returns the pending proposal (repeats+1)"},
	},
	Doc: "### Handoff capsules\n\n`kind=handoff` stores a handoff capsule for the next session, in any client, instead of " +
		"proposing a memory: session evidence, never verified or pushed as memory. `content` is one JSON object " +
		"(`xmustard.handoff/v1`) with only these members: `goals` (list, required), `what_happened` (list), `identifiers` " +
		"(list, kept verbatim: paths, symbols, ids, commands), `errors_and_fixes` (list of `{error, fix}`), `current_state` " +
		"(required), `next_step` (required), `lookup_hints` (list); at most 500 words, 20 items per list and 1000 bytes " +
		"per text. Anything else is rejected with every violation named. `paths` are hashed, so `ground` lists the capsule " +
		"with the paths that changed since (`handoffs[].stale_paths`). `session_id` is your session's execution key " +
		"(`claude:<session>`, which a Claude Code SessionStart hook names), else the capsule goes under this MCP session. " +
		"Secrets are redacted. The result's `id` is `handoff:<n>`.\n\n" +
		"A proposal is checked against the workspace before it is written. An exact restatement (after " +
		"lower-casing and collapsing whitespace) of a served memory is recorded as a corroboration of it: " +
		"`outcome` is `corroborated`, `duplicate_of` names it and `corroborations` counts the principals that " +
		"restated it; nothing new is created. It is created instead, with a warning saying why, when it names " +
		"`supersedes`, `claims` or `relations`, asks for another kind, topic, tags or expiry, declares a path " +
		"the memory does not have, or cites an untrusted capture the memory is clean of (dedupe never launders " +
		"quarantine). Otherwise `outcome` is `created`. Either way `possible_duplicates` lists active memories " +
		"it restates: " +
		"`exact`, `near` (Jaccard of character 3-grams >= 0.9) or `similar` (>= 0.5), with `similarity`; short " +
		"or low-entropy text only matches exactly. `possible_conflicts` are advisory: tier 1 `claim` (claims " +
		"on one subject exclude each other), tier 2 `contradiction` (a shared anchor and most words in common, " +
		"but different numbers, versions or commands, or only one negates or deprecates), tier 3 " +
		"`path_overlap`. `suggested_supersedes` names served memories it may replace (near duplicates and tier " +
		"1-2 conflicts): pass them as `supersedes`, or verify the other `duplicate_of` the served one (the " +
		"target must be served), which merges it once its gate's number of principals agree. `anchors` are " +
		"what the text is about: paths, symbols (identifiers resolved against the code index), identifiers, " +
		"commands, env and config keys, error " +
		"codes, URLs and quoted code placed on file lines, each with `fanout`, the memories you may read that " +
		"share it (served ones, and pending ones for the verifier and human-approver roles). Secrets are " +
		"redacted from claims as from the text. " +
		"`claims` states `subject|predicate|object` statements separated by `;`, the predicate one of " +
		"requires, forbids, runs_with, configured_as, pinned_to, deprecated_by, owned_by, replaces; subjects " +
		"compare case-insensitively, and recall filters on them with `subject` and `predicate`. `relations` " +
		"are `kind:entry_id` edges, the kind one of refines, contradicts, duplicates, references. A principal " +
		"may hold at most XMUSTARD_MEMORY_PENDING_QUOTA (500) pending proposals per workspace, and a " +
		"workspace at most XMUSTARD_MEMORY_ACTIVE_ENVELOPE (100000) active memories. " +
		"`tier`: core memory is pushed into every session (initialize instructions, SessionStart) once a human approver " +
		"approved its served revision; deferred memory (the default) appears there only as a title in the deferred index. " +
		"`valid_from` (a UTC date or an RFC 3339 time) backdates when the fact became true: the " +
		"memory's validity interval starts there instead of at its promotion, so recall `as_of` finds it at any point " +
		"inside it. It is validated and refused by name when malformed, not defaulted. Choosing a tier, at proposal " +
		"or with op=tier (entry_id, tier, reason), needs a human approver, and core must fit the " +
		"workspace's core budget. The workspace's write policy checks every write server-side: a refusal lists its " +
		"violations as {field, rule, limit, actual}.\n\n" +
		"Every write result also carries `outcome_v2`, one arm of a closed union: `created`, `corroborated`, " +
		"`updated` (a revision, tier, lifecycle state or expiry changed), `already_exists` (the requested state " +
		"already held, so nothing changed), `conflict` (a lost lease, a readonly verified entry, a quota), " +
		"`stale_revision` (a base revision that is not the head, with `current_revision` and `current_digest` to " +
		"rebase on), `locked` (another writer holds the store; retry) or `refused` (invalid, unauthorized or " +
		"policy-refused before it ran). A refusal body carries the same `outcome` and a stable `code` beside " +
		"`error`. A lock answers 423, a conflict and a stale revision 409. An arm a client does not know is never " +
		"success: only `created`, `corroborated` and `updated` are.\n\n" +
		"`idempotent` opts a proposal into same-principal idempotency: a repeat of the same content (after " +
		"lower-casing and collapsing whitespace) in the same workspace and scope returns the pending proposal already " +
		"held with `outcome` `created` and its `repeats` counter incremented, instead of writing a second entry. A " +
		"repeat is a restatement, not a vote: it reaches no quorum and never promotes, so it cannot stand in for a " +
		"peer's approval. The default is off, so a call without it writes a new proposal each time.",
	// Proposing is additive (never destroys state). Without `idempotent` each call is a
	// new proposal; with it a same-principal repeat folds onto the pending one.
	Annotations: Annotations{Title: "Propose a memory"},
	Output: map[string]string{
		"id": "string", "workspace_id": "string", "status": "string", "promoted": "boolean",
		"verification_mode": "string", "required_verifications": "integer",
	},
	Build: func(a map[string]string) (string, string, string) {
		// content goes in the JSON BODY, not the URL, so durable memory text is not
		// exposed in access logs / error strings (XM-NEW-018).
		payload := map[string]any{}
		for _, k := range []string{"content", "title", "op", "entry_id", "reason", "old_string", "new_string", "description", "expires", "valid_from", "run_id", "kind", "topic", "tier", "session_id", "job_id", "decision"} {
			if a[k] != "" {
				payload[k] = a[k]
			}
		}
		for _, k := range []string{"paths", "supersedes", "evidence", "tags"} {
			if a[k] != "" {
				payload[k] = splitCSV(a[k])
			}
		}
		if claims := parseClaims(a["claims"]); len(claims) > 0 {
			payload["claims"] = claims
		}
		if rels := parseRelations(a["relations"]); len(rels) > 0 {
			payload["relations"] = rels
		}
		if n, err := strconv.ParseInt(a["base_revision"], 10, 64); err == nil {
			payload["base_revision"] = n
		}
		if a["idempotent"] == "true" {
			payload["idempotent"] = true
		}
		b, _ := json.Marshal(payload)
		return "POST", wsPath(a, "/context"), string(b)
	},
}

// parseClaims reads "subject|predicate|object" claims separated by ";". A claim with
// another shape keeps its text as the subject, so the API refuses it by name.
func parseClaims(s string) []map[string]string {
	var out []map[string]string
	for _, c := range strings.Split(s, ";") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		parts := strings.SplitN(c, "|", 3)
		if len(parts) != 3 {
			parts = []string{c, "", ""}
		}
		out = append(out, map[string]string{"subject": strings.TrimSpace(parts[0]),
			"predicate": strings.TrimSpace(parts[1]), "object": strings.TrimSpace(parts[2])})
	}
	return out
}

// parseRelations reads "kind:entry_id" relations.
func parseRelations(s string) []map[string]string {
	var out []map[string]string
	for _, r := range splitCSV(s) {
		kind, target, _ := strings.Cut(r, ":")
		out = append(out, map[string]string{"kind": strings.TrimSpace(kind), "target": strings.TrimSpace(target)})
	}
	return out
}
