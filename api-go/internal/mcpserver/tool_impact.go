package mcpserver

import "xmustard/api-go/internal/workspaceops"

// maxImpactDepth bounds max_depth for symbol= (PAR-IMP-04: 1 to 32, default 3); a
// trace allows 30 and defaults to 10 (PAR-IMP-07), which the API checks.
const maxImpactDepth = 32

var impactTool = &Tool{
	Name:        "impact",
	Description: "Blast radius. symbol= → dependents by depth (d1 breaks), risk, completeness. Go/TS/Rust/Python/Java edges resolved; others by name: leads, not proof. path= → a file's lexical referrers. from=&to= → shortest path, per-hop edges. No args → changes since baseline.",
	Args: []Arg{
		workspaceArg,
		{Name: "symbol", Type: typeString, Desc: "name, Container.name, UID or path"},
		{Name: "path", Type: typeString, MaxLen: maxPathArg, Desc: "a repo-relative file"},
		{Name: "from", Type: typeString, Desc: "trace from here"},
		{Name: "to", Type: typeString, Desc: "trace to here"},
		{Name: "max_depth", Type: typeInteger, Min: 1, Max: maxImpactDepth, Desc: "hops (default 3; path= 4)"},
	},
	// Impact v2 (WS-35): typed filters, per-depth paging and diff-to-symbol scopes, and
	// the output budget (WS-36), are accepted everywhere and listed only in the full
	// schema profile; the docs resource documents them. cursor= continues a cut tier
	// (WS-59e), and the two paging members are listed for the same reason.
	Advanced: append([]Arg{
		{Name: "op", Type: typeString, Enum: workspaceops.ImpactOps,
			Desc: "occurrences or a read-only plan instead of the tiers; rename: planned edits, delete: blocking refs"},
		// WS-59f: rename's own argument, a proposed name the plan writes; a plan never
		// applies it. Advanced like the rest, documented at xmustard://docs/tools.
		{Name: "new_name", Type: typeString, MaxLen: 256, Desc: "op=rename: the new name"},
		{Name: "direction", Type: typeString, Enum: []string{"upstream", "downstream"}, Desc: "dependents (default) or dependencies"},
		{Name: "relation_types", Type: typeString, List: true, Enum: workspaceops.RelationTypes, MaxLen: 128,
			Desc: "edge kinds (default CALLS,IMPORTS,EXTENDS,IMPLEMENTS)"},
		{Name: "min_confidence", Type: typeNumber, Min: 0, Max: 1, Desc: "min edge confidence"},
		{Name: "include_tests", Type: typeBoolean, Desc: "walk tests (default false)"},
		{Name: "limit", Type: typeInteger, Min: 1, Max: 500, Desc: "per tier (default 50), or per op= page"},
		{Name: "offset", Type: typeInteger, Min: 0, Max: 50000, Desc: "skipped per tier"},
		{Name: "summary_only", Type: typeBoolean, Desc: "counts, risk, no items"},
		{Name: "timeout_ms", Type: typeInteger, Min: 1, Max: 60000, Desc: "walk budget (default 10000)"},
		// C-WEIGHTED: the tier order, Advanced like the rest (the default stays path).
		{Name: "order", Type: typeString, Enum: workspaceops.ImpactOrders, Desc: "sort tiers: path (default), score"},
		{Name: "scope", Type: typeString, Enum: workspaceops.ChangeScopes, Desc: "diff symbols and dependents"},
		{Name: "base", Type: typeString, MaxLen: 256, Desc: "scope=compare|range: base"},
		{Name: "head", Type: typeString, MaxLen: 256, Desc: "scope=compare|commit|range: head"},
		{Name: "worktree", Type: typeString, MaxLen: 4096, Desc: "another checkout to diff"},
		// WS-59e: the tier cursor, declared here because budgetArgs omits it for a
		// non-Paged budget tool. Advanced, documented at xmustard://docs/tools; an
		// explicitly empty cursor= is refused by the API, which can see the parameter's
		// presence in a way the schema cannot.
		{Name: "cursor", Type: typeString, MaxLen: maxSearchCursorLen, Desc: "next_cursor of the previous page"},
	}, budgetArgs("impact")...),
	Doc: impactDoc + "\n" + budgetSpec("impact").Markdown(),
	// depth is the API's query name; a UID goes where a symbol does
	Aliases:     map[string]string{"depth": "max_depth", "uid": "symbol"},
	PathArg:     "path",
	Annotations: Annotations{Title: "Estimate change impact", ReadOnly: true},
	// symbol=: symbol, by_depth, risk; nullable impacted_count is not listed.
	// path=: found, impacted_count (and impacted); from=&to=: found, length; scope= and no
	// args: changed symbols, unmapped_files and since. Graph reads carry freshness and coverage.
	// Other members
	// (counts, hops, affected) are returned but not listed, to keep tools/list within
	// its cap. A paged form reports has_more and next_cursor.
	Output: map[string]string{
		"symbol": "string", "unmapped_files": "array", "by_depth": "array", "risk": "string",
		"found": "boolean", "length": "integer", "since": "string",
		"has_more": "boolean", "next_cursor": "string",
		"freshness": "object", "coverage": "object",
		// op= (WS-59d): the occurrence page's members (occurrences, total,
		// next_cursor, epistemic) are returned but not listed, like counts, hops and
		// affected, so the lean schema keeps only the members every form shares.
	},
	MaxResultChars: boundedResultChars,
	// Every argument goes to the API, which picks the form and refuses an argument of
	// another form (workspaceops.CheckImpactRequest), so no filter is dropped unsaid.
	Build: func(a map[string]string) (string, string, string) {
		kv := make([]string, 0, 2*len(impactQuery))
		for _, name := range impactQuery {
			param := name
			if name == "max_depth" {
				param = "depth" // the API's name
			}
			kv = append(kv, param, a[name])
		}
		// The output budget follows the tool's own arguments (WS-36). impact is not a
		// Paged budget tool (WS-35 pages its tiers itself), so budgetQuery sends
		// max_chars alone and cursor= travels with impactQuery above (WS-59e).
		return "GET", query(wsPath(a, "/changes/since-index"), append(kv, budgetQuery("impact", a)...)...), ""
	},
}

// impactQuery is every impact argument in the order the API receives it: the forms'
// own arguments, then the walk's, then paging. cursor= is here (WS-59e) so every
// declared argument is forwarded by the one table; budgetQuery omits it because the
// budget layer does not page impact's tiers.
var impactQuery = []string{"path", "symbol", "from", "to", "direction", "scope", "base", "head", "worktree",
	"op", "new_name", "relation_types", "min_confidence", "include_tests", "max_depth", "limit", "offset",
	"summary_only", "timeout_ms", "order", "cursor"}

// impactDoc is the docs resource's paragraph on impact v2.
const impactDoc = `symbol= accepts a name, Container.name, a UID or a file path; a class or interface is also seeded with its constructors and its file (upstream) or its members (downstream). Results group by depth: 1 WILL BREAK, 2 LIKELY AFFECTED, 3+ MAY NEED TESTING, each paged by limit and offset. risk (upstream only) is CRITICAL when direct dependents >= 30, affected execution flows >= 5, modules >= 5 or impacted >= 200; HIGH at 15, 3, 3, 100; MEDIUM at 5 direct or 30 impacted; LOW otherwise; UNKNOWN when the target does not resolve (impacted_count is null) or an upstream walk finds no dependents, which wins over every threshold: an entry point with no dependents stays UNKNOWN whatever its flows. A level the flow thresholds raised says so in risk_note and names the flows. A resolved downstream request has no risk score. epistemic.completeness is exact only when no resolver drop, lexical edge, coverage loss or cap could hide a dependent; otherwise lower_bound with causes and boundaries. A flows_unavailable or flows_truncated cause is about the affected flows and the risk, not the dependents, so it leaves completeness as is: completeness can be exact beside such causes. Arguments of another form (for example direction with from=&to=, or two of symbol=, path= and from=&to=) are refused.

Each item names via, its best parent at the previous depth, and edge, the edge from it. score (0 to 1, four decimals) is the best over its parents of the parent's score × that edge's confidence × a relation weight (CALLS 1.0, EXTENDS and IMPLEMENTS 0.9, USES and ACCESSES 0.6, IMPORTS 0.5, a lexical tests edge 0.7; HAS_METHOD and HAS_PROPERTY 0 upstream, 0.3 downstream) × 0.6 per hop, and 0 below 0.05: the floor ranks and never removes, so every dependent is still listed. A target scores 1. break_kind is what the edge from via breaks: call, type, import or use. order=score sorts each tier by score, highest first, then by path and line; the default, order=path, sorts by path, line and name, as before scores existed. counts.direct_calls and counts.importers count the depth-1 dependents with a call and with an import edge into a target; direct, the risk metric, counts every depth-1 dependent. Upstream, a target in a resolver-backed language also takes, through its file, the lexical file edges from files of languages without a resolver (a Kotlin file naming a Java class): such a dependent is found by name at confidence 0.5, provenance lexical, via the target's file, and the cause lexical_dependents counts them, so the answer is a lower bound.

affected_flows (upstream only) lists the execution flows (the flows of index flows: an entry point and the steps its bounded walk over resolved calls reaches) that the target or a dependent is a member of, at most 10, nearest first, then cross-community before intra, then label; affected_flows_total counts them all. A flow is one entry point's walk over resolved calls that reaches at least 3 steps: entry points are the 200 best-scoring candidates outside test and fixture code (a test file's symbols, or a declaration marked as a test), and each walk goes at most 10 calls deep and 4 callees per symbol. A symbol that only shorter walks reach is in no flow, so an empty affected_flows with no flows cause means no flow of that shape touches the answer, not that no code path does. Each is {id, label, class, entry, touched_steps, first_touch_depth}: touched_steps counts the flow's members the answer reaches, first_touch_depth the walk depth of the nearest (0 for the target). Membership is each flow's listed steps and entries, so when a bound of the generation's flows build bit the count is a lower bound: each bound that can keep a symbol out of a flow is then a cause with its count (flows_truncated:candidates, flows_truncated:flows, flows_truncated:retained, flows_truncated:depth, flows_truncated:branching, flows_truncated:step_lists) and, when the answer lists at least one affected flow, the risk_note reads at least below CRITICAL, where a flow the bound kept out could still raise the level (an entry point without dependents that lists flows notes that they are a lower bound). The flows are built once per index generation, in the background, under a step budget and a 5 s wall-clock net that do not follow timeout_ms, and no call waits for that build, with or without the resident worker, for symbol= and scope= alike: an upstream call whose generation has no built flows yet gets affected_flows null with the cause flows_unavailable:pending and starts the build as admitted heavy work (asked again at most every 10 s while the heavy slot refuses it, for example while the slot is busy or memory is short), and a later call reads the built flows. A build that ran is not repeated within the generation: one that ran out leaves affected_flows null for the whole generation with the cause flows_unavailable:steps or flows_unavailable:time, one refused because the resolved call graph is larger than the build takes on (more than 300,000 resolved CALLS, EXTENDS and IMPLEMENTS edges between its symbols) with flows_unavailable:size, one that failed on its segment (the store's rows disagree with the graph segment) with flows_unavailable:error, and one that could not finish a read or store its outcome (the store did not open, a read failed, the file was not written) is not asked again, so its generation keeps answering flows_unavailable:pending until the next generation or a restart of the API. Under any flows_unavailable cause the risk_note says the flows were not counted. affected_flows is null downstream, on a graph without a code index, and when the walk reached no file of a resolver-backed language (flows are built over resolved calls only).

path= (WS-FIX-05) lists the files that reference a symbol the file defines, with their distance, over the file-level lexical graph: max_depth 1 to 4 (default 4), no filters or paging; found is false when the graph does not hold the file. For resolved tiers and risk from a file, pass it as symbol=.

scope= reads a diff (system and global Git configuration ignored, every diff option pinned): unstaged (index to working tree), staged (HEAD to index), all or workspace (HEAD to working tree), compare (base to the working tree, or to head), commit (head's first parent to head, default HEAD), range (merge-base of base and head to head); a revision the scope does not take is refused. worktree, an absolute path, diffs another checkout of the repository. Working-tree scopes include untracked files. Each changed file is parsed on both sides, so spans are current; each changed_symbols[].change is added, removed, cosmetic (signature and body hashes equal: a comment, docstring or layout edit), body, signature or moved (removed in one place and added in another with a unique match on kind and body hash, or else on kind, name and signature; it carries from_path and from_line). change=moved is a move across files or containers; graph_match=moved only says the index has the symbol on another line of the same file. contract_break is true for a signature change, a removed export, or a moved export whose old place still has importers (old_importers lists them and their source: graph, counting imports of the old file, uses of the old symbol and of its containers, through which a member is imported (a same-named sibling is never taken for the old symbol); or imports_table when a fresh index no longer holds the old file; a file of the diff counts when its new side still imports the symbol there or, in Go and Java, still names it from the old package without an import; a Go move within one package, or a symbol the old file re-exports from its new place, breaks nothing); it is "unknown" when those importers cannot be read or a TS/JS import through a path alias or package specifier the index does not resolve may name it, with contract_break_unknown naming the cause and contract_breaks_unknown counting them, and false otherwise. severed_callers, on a changed export whose contract_break is true, lists the uses of its old name in indexed files outside the diff (a moved one's only in its old importers' files), so a rename or delete still names its callers once the index has moved on: each {path, line, caller, caller_kind, drop_cause (the resolver's causes when it could not bind the name there)}, at most 20 with total, provenance name_match (a namesake's use is listed too), truncated when more than 10000 references were read; severed_callers_total sums them over every changed symbol, null without a reference table; severed_callers_unknown says why the sum is not exact (the diff listing was cut at 1000 files). A changed function or method with both places carries complexity {before, after}, each {cyclomatic, cognitive, max_nesting}, and complexity_rise when its cognitive complexity rose by at least 5 to at least 15 (a flag, never a block; complexity_rises counts them). When a side's file parsed with errors its numbers are lower bounds and complexity.lower_bound names the side (before, after or both); a lower-bound before never sets complexity_rise. A named callable declared inside another (a nested def, inner := func(){}, a local arrow function) is measured on its own and is not listed, so an edit inside it moves neither its container's complexity nor complexity_rise. A changed symbol mapped to a graph symbol also lists flows, the ids of the execution flows it is a member of (the ids affected.affected_flows uses, at most 10 by id, with flows_total counting them all; absent for a symbol placed only by its file, for a cosmetic change (it is not walked), and whenever affected.affected_flows is null). affected is the upstream walk from every changed symbol but the cosmetic ones, a moved symbol walking from its old place; unmapped_files lists changed, parsed source files without graph-mapped symbols.

companions (symbol= and scope=, not with summary_only) are the files Git history says usually change together with the answer's files: for symbol= the files defining the target, read at HEAD; for scope= the diff's changed files, read at the diff's old side (HEAD for a working-tree or index scope, base for compare, head's first parent for commit, the merge base for range), so a commit never vouches for itself. They are leads from history, basis history, never graph edges, and they do not move risk or completeness. The read takes the year before that commit (at most 2000 non-merge commits touching the files, renames not followed), skips commits touching more than 30 files, and weighs each commit by 0.5^(age/180 days); for a changed file d and a candidate f, confidence is the weighted share of d's commits that also touch f, the best over the changed files (with names that d), and support the most commits one changed file shares with f. A companion needs support 3 and confidence 0.4. At most 10 are listed, highest confidence first: {path, confidence, support, last_together, with, generated (a lockfile or generated file, which co-change mechanically; lockfile marks the former)}. Files of the change, secret paths (.env, keys) and files missing at that commit are never listed. status is ok, skipped (no files, or more than 50), unavailable (a shallow clone, no commits, or Git failed or ran past the read's 8 s budget; reason says which) or not_cached; candidates counts those past both floors, commits_read and commits_skipped_large what was read, commits_capped that the 2000-commit cap cut older history, and pairs_evicted and pairs_refused that the bounded co-change map (20,000 pairs, pairs seen once evicted first) cut counts, so a support may be low. The resident core keeps the last 16 answers by repository, commit and file set, which is what ground's likely_missed reads: an ok answer until newer ones push it out, a shallow clone's unavailable until the clone is unshallowed, another unavailable for 30 s, and a read cut at its budget not at all.

from=&to= searches downstream (from depends on to), then upstream; max_depth defaults to 10 (at most 30), 200 edges per node, 5000 nodes per level, 50000 visited. Without a path it returns the furthest node reached and the caps hit.

A tier that limit cut reports has_more and a next_cursor; pass it back as cursor= to continue at the next page. It is signed for the ranking that asked for the page, so two calls that differ in symbol, scope, symbols, direction, max_depth, timeout_ms, summary_only, relation_types, min_confidence, include_tests, order or limit do not accept each other's cursor, and a cursor signed before the score ranking is refused. cursor= and offset= both name the page position, so giving both is refused; the trace (from=&to=) and file (path=) forms have no tier page and refuse a cursor. A summary_only page carries no items and issues no cursor. If max_chars trims the page below what the core returned (the output_budget report names the stage), next_cursor is re-signed to continue at the first item you did not receive, so it still skips nothing. When a rung removed the tiers altogether there is nothing to sign: has_more is false, truncated names the cut, and offset= reaches the rest.

op= (WS-59d) replaces the depth tiers with the symbol-level occurrences of the symbol: op=refs lists every use of the name, op=definition the symbols that declare it, op=implementations the types that implement or extend it. Each occurrence carries the containing symbol's name path, kind and line, the reference's own kind, a ±1-line snippet of the reference (numbered, secret words masked), and its provenance: name_match when the reference's language has a scope resolver, lexical otherwise, and either way a lead rather than proof. The reference table records which symbol contains a use, not that the use binds to the target, so a same-language name match is reported as a name match and never as a resolved edge; the row is the caller's to judge from its snippet. A reference outside any symbol is reported with kind File and the file's path as the name. The occurrence page is paged by limit and continued by next_cursor, which is bound to this symbol and this operation; a cursor from another occurrence call, an edited one, or one passed with offset is refused. completeness is exact only when every occurrence is a resolved edge and no reference to the name went unbound; a name match or a lexical row makes it lower_bound with the cause counts. offset, direction, relation_types, min_confidence, include_tests, max_depth, summary_only and timeout_ms describe the tier walk, so they are not read with op=.

op=rename and op=delete (WS-59f) answer a read-only refactor plan: xMustard never applies an edit. op=rename takes new_name (at most 256 bytes) and returns edits, each {path, range, old, new} with the reference's provenance (name_match or lexical), its confidence and a ±1-line snippet. range is {line, col, end_line, end_col}, 1-based, counting characters on the line (the index stores byte offsets; a span whose line could not be read keeps the byte column, and snippet_unavailable says why). A plan lists one edit per place the old name occurs, including an import line and an export/re-export of it: import { X } from "./m" and export { X } are places a rename must rewrite, and they block a delete. A plan is safe only when the index declares the symbol, the plan is complete and every edit is a bound edge; the reference table binds no reference to the declaration it uses, so a same-language name match is a namesake's use as readily as the target's, and a rename is labelled unsafe (safety: unsafe) with the lexical and name_match causes in epistemic. op=delete returns safe and blocking_refs: safe is true only when the index declares the symbol and nothing references it, and every reference that does is listed as a blocking ref, each with its containing symbol's name and kind, its range, provenance and snippet. A name the index does not declare (a misspelling, or a symbol declared only outside the index) is found: false and never safe. Plan rows page by limit and continue by next_cursor, bound to this symbol and this operation; a cursor from an occurrence list, another plan, an edited one or one passed with offset is refused. new_name is refused with any operation but rename.
`
