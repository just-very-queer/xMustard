package mcpserver

import "xmustard/api-go/internal/workspaceops"

// maxSearchLimit bounds the hits one search returns.
const maxSearchLimit = 50

// maxRevArg bounds a revision argument (gitdiff.MaxRefLen).
const maxRevArg = 256

// searchQueryArgs are the search arguments that travel as query parameters under
// their own names.
var searchQueryArgs = []string{"q", "mode", "lang", "seed", "limit", "cursor", "path_glob",
	"kinds", "depth", "include_body", "include_info", "substring", "max_lines", "max_bytes",
	"timeout_ms", "metric", "rev", "pickaxe", "author", "since", "until"}

var searchTool = &Tool{
	Name: "search",
	// The lean schema has zero byte headroom — the caps equal the measured sizes — so the
	// two new modes and their two output members are paid for out of this description and
	// its argument descriptions, never by raising a cap (§5.1 rule 9; WS-18, WS-21 and
	// WS-35 trimmed the same way).
	//
	// What was NOT taken is anything `TestToolDescriptionsStateImplementationLimits`
	// pins: "function bodies", "doc sections" and "typo tolerance (not meaning)" are WS-18
	// wording that names what the bm25 lane actually reads and what trigram tolerance is
	// not, and that test is a contract rather than a snapshot. Those three phrases cost
	// 47 bytes and stay. What went instead is the per-mode gloss ("text (body)",
	// "exact/regex (spans)", "symbol: name path", "snippets"), which the `mode` enum's own
	// values and `xmustard://docs/tools` already carry; `Doc` is not rendered in
	// tools/list, so moving text there costs nothing there.
	Description: "Code search: path:line, reasons. RRF (K=60) of BM25 over function bodies, names, paths, doc sections; trigram typo tolerance (not meaning); reference degree; seed proximity; pattern: ast-grep (`$A && $A()`); exact/regex: spans.",
	Args: []Arg{
		workspaceArg,
		{Name: "q", Type: typeString, Required: true, Desc: "the query"},
		// The history modes (commits, diff) and task decomposition (WS-52) are part of
		// the closed set, so the lean enum names them; their arguments are Advanced.
		{Name: "mode", Type: typeString, Enum: []string{"hybrid", "text", "exact", "regex", "pattern", "symbol", "intent", "commits", "diff", "task"}, Desc: "see DocsURI"},
		{Name: "lang", Type: typeString, MaxLen: 256, Desc: "pattern: ast-grep hint; else a filter"},
		{Name: "seed", Type: typeString, Desc: "proximity seed"},
		{Name: "limit", Type: typeInteger, Min: 1, Max: maxSearchLimit, Desc: "max hits"},
	},
	// Paging and path filters (WS-18), the symbol lookup's options and the output
	// budget (WS-36), and the scan lane's three caps (WS-59c): accepted everywhere,
	// listed only in the full schema profile.
	Advanced: append([]Arg{
		{Name: "cursor", Type: typeString, MaxLen: maxSearchCursorLen, Desc: "next_cursor of the previous page"},
		{Name: "path_glob", Type: typeString, MaxLen: 256, Desc: "only paths matching this glob (** crosses /)"},
		{Name: "kinds", Type: typeString, MaxLen: 256, Desc: "mode=symbol: Function,Method or -Variable"},
		{Name: "depth", Type: typeInteger, Min: 0, Max: workspaceops.NavMaxDepth, Desc: "mode=symbol: child levels"},
		{Name: "include_body", Type: typeBoolean, Desc: "mode=symbol: add bodies"},
		{Name: "include_info", Type: typeBoolean, Desc: "mode=symbol: add signatures, docs"},
		{Name: "substring", Type: typeBoolean, Desc: "mode=symbol: substring"},
		{Name: "max_lines", Type: typeInteger, Min: 1, Max: workspaceops.SearchScanMaxLines, Desc: "exact/regex: spans to report"},
		{Name: "max_bytes", Type: typeInteger, Min: 1, Max: workspaceops.SearchScanMaxBytes, Desc: "exact/regex: bytes to scan"},
		{Name: "timeout_ms", Type: typeInteger, Min: 1, Max: workspaceops.SearchScanTimeoutMS, Desc: "exact/regex: time budget"},
		// The vector metric the fuzzy lane reports and ranks by (WS-N9): the closed
		// cosine|dot|euclidean, cosine by default. Advanced like the rest, so the lean
		// schema costs nothing and the full profile grows by exactly its measured size.
		{Name: "metric", Type: typeString, Enum: workspaceops.DistanceMetrics, Desc: "cosine|dot|euclidean: fuzzy score mapping"},
		// History search (WS-52): mode=commits|diff answers one bounded git log, and
		// rev= reads a committed tree. Both are Advanced (documented at DocsURI), so the
		// lean schema's byte cap does not move.
		{Name: "pickaxe", Type: typeString, Enum: []string{"message", "string", "regex"}},
		{Name: "author", Type: typeString, MaxLen: workspaceops.HistoryMaxAuthorLen},
		{Name: "since", Type: typeString, MaxLen: workspaceops.HistoryMaxDateLen},
		{Name: "until", Type: typeString, MaxLen: workspaceops.HistoryMaxDateLen},
		{Name: "rev", Type: typeString, MaxLen: maxRevArg},
	}, budgetArgs("search")...),
	Doc: modesDoc + "\n" + symbolSearchDoc + "\n" + scanSearchDoc + "\n" + metricSearchDoc + "\n" + historySearchDoc + "\n" + taskSearchDoc + "\n" + budgetSpec("search").Markdown(),
	// Claude Code drops a tool argument named exactly "query" (see recall).
	Aliases:     map[string]string{"query": "q"},
	Annotations: Annotations{Title: "Search code", ReadOnly: true},
	// hybrid: query, total, hits, omitted, next_cursor; pattern: match_count, truncated;
	// symbol: total, symbols (returned, not listed, to keep tools/list within its cap);
	// exact/regex: spans and bytes_scanned beside truncated, which is already listed.
	// `cut` and `files_skipped` are NOT advertised: they are diagnostics the scan names in
	// `degradations` in prose, and listing them costs 63 bytes of the lean schema's
	// zero-headroom budget for a caller who reads them there anyway (§5.1 rule 9: the
	// lean schema advertises what a call needs, not everything the answer can carry).
	Output: map[string]string{
		"workspace_id": "string", "query": "string", "total": "integer", "hits": "array",
		"omitted": "integer", "next_cursor": "string",
		"match_count": "integer", "truncated": "boolean", "generated_at": "string",
		"spans": "array", "bytes_scanned": "integer",
	},
	MaxResultChars: boundedResultChars,
	Build: func(a map[string]string) (string, string, string) {
		kv := append(argQuery(a, searchQueryArgs), budgetQuery("search", a)...)
		return "GET", query(wsPath(a, "/search"), kv...), ""
	},
}

// symbolSearchDoc documents search mode=symbol.
const symbolSearchDoc = "### mode=symbol\n\n`q` is a name path over the code index: `name` matches every non-local symbol so " +
	"named (with `substring`, every name containing it, case-insensitive); `A/b` matches `b` whose containers end " +
	"with `A`; `/A/b` matches from the file's top level; `b[i]` keeps the i-th (0-based, source order) of one name " +
	"path in a file (overloads). `path_glob` scopes files; `kinds` includes (`Function,Method`) or excludes " +
	"(`-Variable`) kinds; `depth` (0 to 3) lists children; `include_info` adds the signature line and leading doc " +
	"comment, `include_body` the body, both sliced from the working tree (never stored), withheld with the reason " +
	"under `unavailable` when the file changed since it was indexed or is a secret path. Matches are ranked by " +
	"`relevance` and carry `uid`, `name_path`, `kind`, `path`, `lines`. `limit` (default 10) is the page and the " +
	"most matches listed: past it, `refine` maps each file to its matching name paths (`total_candidates`, " +
	"`candidates_truncated`), and `next_cursor` continues. `ambiguous` is true when the matches are more than one " +
	"symbol; `explain(uid=...)` then picks one.\n"

// scanSearchDoc documents search mode=exact|regex (WS-59c).
const scanSearchDoc = "### mode=exact|regex\n\n`q` is matched against the working tree's bytes, not ranked: `exact` takes it " +
	"literally and case-sensitively, `regex` as a pattern. Every occurrence is one span with `path`, `line`, " +
	"`column`, `byte` and `len`; two occurrences on one line are two spans. `path_glob` and `lang` mean here what " +
	"they mean in the hybrid, and `hits` is empty. Three caps bound the scan and each is reported rather than " +
	"implied: `max_lines` (default and ceiling 200) spans listed, `max_bytes` (4194304) bytes read and reported " +
	"as `bytes_scanned`, `timeout_ms` (2000) wall clock. A cap above its ceiling is refused, never clamped. A cap " +
	"that fires sets `truncated` and names itself in `cut` (`lines`, `bytes`, `time`) and in `degradations`, with " +
	"`files_skipped` counting the files never opened. A secret path is never read: it appears in `degradations` and " +
	"under `coverage.loss_counts`, never in `spans`. A pattern the engine refuses is reported, not answered as " +
	"`no match`; so is a Unicode word boundary (`(?u)\\b`), which the scan does not support. A match may span " +
	"lines, and `^`/`$` anchor the file unless `(?m)` is set. When a cap stops the scan inside a file, every listed " +
	"span is still the whole file's own, and `degradations` names that file and the byte from which its " +
	"occurrences are not listed."

// historySearchDoc documents search mode=commits|diff (WS-52, PAR-RET-08).
const historySearchDoc = "### mode=commits|diff\n\nOne bounded `git log` over the workspace: `commits` lists commits whose message " +
	"matches (`pickaxe=message`, the default, or `pickaxe` omitted: `--grep`) or whose change matches (`pickaxe=string` for `-S`, " +
	"`regex` for `-G`); `diff` lists commits' patches. `path_glob` (comma-separated paths) scopes the log, `author`, `since`, `until` and " +
	"`rev` narrow it, and `limit` is the most commits (at most 50; more is a 400, not a clamp). Each commit carries its `sha`, `subject`, `author` and `date`, " +
	"its `paths`, and for `diff` up to 400 patch lines. A commit's files or patch is a second bounded Git child, and the page is capped " +
	"at 4 MiB in total (records, paths and patches together): a page that reaches the cap sets `truncated`, names `cut=bytes` and says " +
	"which commits carry no patch. A secret path (`.env`, a key file, `.netrc`) is never returned: its patch is withheld and named in " +
	"`degradations`, its path is never listed, and a `path_glob` naming one is a 400. A `-S`/`-G` pickaxe always excludes every secret " +
	"path (the templates `.env.example`, `.env.sample` and `.env.template` stay readable), whether or not a `path_glob` was sent, and " +
	"the page says so in `degradations`: the pickaxe answers whether a string or regex occurs in a changed line, so without the " +
	"exclusion its commit-or-not answer would read a secret file's content one character at a time. A path filter carrying Git " +
	"pathspec magic (`:(top)`, `:/`, `:(glob)`, `:(icase)`, `:(exclude)`, `:!`) is a 400: magic decouples a path from the " +
	"repository root the filter was checked against, and a caller's own `:(exclude)` is applied after every include and can narrow " +
	"the secret exclusions' reach. A `mode=diff` patch line is masked for credential-shaped words (a `ghp_` or `AKIA` committed into " +
	"an ordinary file) as the hybrid lane's snippets are, and the page names the count in `degradations`. A merge commit shows its first " +
	"parent's diff. The children run under the hardened diff policy (no hooks, no fsmonitor, no repository configuration, `GIT_*` and " +
	"`XMUSTARD_*` scrubbed), each one admitted through the helper-child limit and run in its own process group. A stale memory attaches " +
	"the commits that touched its own paths the same way.\n"

// taskSearchDoc documents search mode=task (WS-52, PAR-RET-07).
const taskSearchDoc = "### mode=task\n\nA multi-sentence task (at most 16 KiB) decomposes deterministically (no model) into `identifiers` " +
	"(declaration-shaped names), `paths` (path-shaped tokens a file answers) and `concepts` (the rest, stop words dropped), " +
	"under `decomposition`. At most `limit` (default 5, at most 10; more is a 400, not a clamp) `ranges` answer, each with `kind` (symbol or file), " +
	"`path`, `lines`, and a `why` naming its lane (`frame`, `identifier`, `path`, `concept`, `editloc`, `neighbour`) and the matched words, plus the served " +
	"`memories` that name its path. `kind` is `symbol` or `file`; a memory rides beside the range it is anchored to, not as a range of its own. " +
	"`path_glob` scopes every lane (PAR-RET-07's directory scoping). The page is the lanes' reciprocal rank fusion (RRF, K=60): " +
	"a range scores the sum of 1/(60+rank) over the lanes that found it, so one that two lanes agree on rises; a tie goes to " +
	"the lane order `frame`, `identifier`, `path`, `concept`, `editloc`, `neighbour`. Two floors come before the score: each trace's " +
	"innermost repository frame (below), then every range the identifier or path lane produced (each ranks 1 in its lane), so " +
	"an identifier's own symbol outranks a concept's rank and a task naming three functions yields three ranges even when " +
	"a common word ranks higher. A range several lanes found lists them all in `lanes` (its `why` is the first's and names " +
	"the rest). The `editloc` lane is the core's edit-location ranking of the task's wording (one index read, a 60-chunk BM25 pool): its " +
	"`why` starts `lane=editloc:` and keeps the stage's score and reasons, and when that answer is `lower_bound` its causes " +
	"are named once in `degradations`. The `neighbour` lane reads the direct callers and callees of the fused answer's top 3 frame or " +
	"identifier symbols whatever `limit` is, so a smaller page stays a prefix of a larger one (each seed read at most 3 times, " +
	"by UID, then by name path when the UID is stale, then by a candidate's UID when the name is ambiguous: at most 9 index-only reads per answer, " +
	"each a one-shot core process when the resident worker is off) and adds one only when its name path matches a concept word; it fuses at a rank offset of 3. Its " +
	"`why` is `lane=neighbour: neighbour of <symbol> (<edge> <path:line>) matching <words>`, where `<edge>` is `its callee, declared at`, " +
	"`its caller, calling it at` (the caller's first call of the symbol, through the name it was bound by, an import alias included; or for a language without the scope resolver its first reference to the name), or `its caller, declared at` for a caller the resolver " +
	"bound by a unique name only or one whose references do not prove which line is its call (a namesake it calls first, say); a binding that is no scope proof, " +
	"or a line that is no proven call, is named after the words. A range another lane also found keeps this whole why after its own (`; also lane=neighbour: ...`), " +
	"and a read that is `lower_bound` names its causes in `degradations`. " +
	"mode=task takes no `rev=`: the index describes the working tree.\n\n" +
	"A pasted traceback, panic or stack dump (Python, Go, Rust, JS/TS, Java/Kotlin, or a bare `path.ext:line`) is read as " +
	"`decomposition.frames` (at most 64): each frame resolves to an indexed file by its exact path, its absolute path " +
	"under the root, or a unique path suffix (two equal candidates leave it `ambiguous`, never guessed); a Java/Kotlin " +
	"frame whose package path matches no tracked path resolves by its file name only when exactly one tracked file has it " +
	"(`via` is `class`; its `why` names the rule; it is `lower_bound` and never ranks as a trace's innermost repository frame). Then it is placed in the narrowest symbol of the file's outline holding its line; " +
	"a line past the end of an unchanged indexed file leaves the frame unresolved, and a frame path without a file extension, " +
	"or outside `path_glob`, is not read (a degradation names it). The `frame` lane's order (its `why` starts `lane=frame:`) is each trace's innermost repository frame, then the " +
	"rest, one range per symbol; each trace's innermost repository frame leads the page ahead of the fusion, and the rest fuse with the other lanes. Frames in installed packages or toolchain sources are counted in " +
	"`decomposition.external_frames` and dropped. A frame is `lower_bound` when its file changed since indexing, when no listed " +
	"symbol holds its line (it answers its file line), when the index holds its file without having read it (oversized or past the byte envelope), or when the class rule resolved it.\n"

// modesDoc carries what search's lean schema no longer has room for (WS-59c): the
// per-mode gloss and the two caveats that distinguish the lanes from each other. The lean
// tools/list has zero byte headroom, and `Doc` is printed at xmustard://docs/tools instead,
// which is where §5.1 rule 9 says an Advanced argument's documentation lives.
const metricSearchDoc = "### metric\n\n`metric` (Advanced; `cosine`, `dot` or `euclidean`, cosine by default) selects how the " +
	"fuzzy lane's score is MAPPED and REPORTED: the cosine default reports the raw cosine exactly as before, and a " +
	"named metric reports its own [0,1] monotone score in `scores.fuzzy` and names itself in the hit's reason. Because " +
	"all three are strictly monotone readings of the one cosine the lane computes, the ORDER is the same under every " +
	"metric. The metric applies only where the fuzzy lane runs (`hybrid` and `intent`); `text`, `symbol`, `pattern`, `exact` " +
	"and `regex` have no fuzzy lane and REFUSE a non-default `metric=` with a 400, never ignore it. An unknown metric is " +
	"also a 400 naming `cosine`, `dot`, `euclidean`."

const modesDoc = "### modes\n\n`hybrid` (default) fuses seven lanes. `text` is the body lane alone: a chunk's own text, " +
	"not its path or its declared names. `exact` and `regex` do not rank at all — they match " +
	"`q` against the working tree's bytes and report one `spans` entry per occurrence " +
	"(`path`, `line`, `column`, `byte`, `len`); two occurrences on one line are two spans. " +
	"`pattern` is an ast-grep structural query and `symbol` is a name path. `intent` requests the opt-in intent lane; unless an operator enabled it, acknowledged the egress notice and recorded a fixture, it answers the deterministic hits with `semantic_unavailable`.\n\n" +
	"The hybrid's rerank lane adds `identifier match`: a declaration naming the query's words ranks ahead of a " +
	"body that merely mentions them (WS-18's reranker, `rust-core/src/index/rerank.rs`). It is the default lane " +
	"and has no mode of its own; the lean description's byte cap omits the phrase, and this paragraph is where it " +
	"stays documented.\n\n" +
	"`lang` is ast-grep's own language under `mode=pattern` and a file-language filter under " +
	"`hybrid`, `text`, `exact` and `regex`; it is not a filter under `mode=symbol`. Trigram " +
	"tolerance in `hybrid` is typo tolerance, not meaning: it matches spellings, not intent."
