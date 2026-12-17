package workspaceops

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"xmustard/api-go/internal/rustcore"
)

// Co-change companions (C-COMPANIONS): the files that usually change together with a
// change set, mined from Git history by the core (`changetrack companions`). impact
// attaches them beside its static answer under their own label (basis "history"): for
// scope= the diff's changed files, for symbol= the files that define the target. ground
// lists the top few as likely_missed, from the resident core's cache only: it never
// starts Git on its own path, and a miss starts a background fill that a later ground
// reads.

const (
	// maxCompanionPaths is the largest change set the core reads history for
	// (rust-core companions::MAX_PATHS); a larger one is skipped without a call.
	maxCompanionPaths = 50
	// companionsTimeout bounds impact's wait for the history read, and
	// companionsBudget is the read's own budget in the core (all of its Git children),
	// shorter by the worker's 2 s kill grace: the core answers (unavailable, when the
	// read ran out) before impact stops waiting, so impact never abandons a handler
	// still running, which would retire the resident worker and its companions cache.
	// A read cut short is not cached; ground's background fill, with the full 60 s,
	// reads it later.
	companionsTimeout = 10 * time.Second
	companionsBudget  = companionsTimeout - 2*time.Second
	// companionsFillTimeout bounds ground's background fill: the core's whole read is
	// bounded at 60 s, so the answer comes back well before this.
	companionsFillTimeout = 70 * time.Second
	// likelyMissedTop is how many companions ground lists.
	likelyMissedTop = 3
)

// companionsReq is one companions read.
type companionsReq struct {
	root string
	// head is the revision whose history is read ("" for HEAD).
	head string
	// cacheOnly answers from the resident LRU or not_cached and never starts Git.
	cacheOnly bool
	// topRelative says paths are relative to the repository's top level (ground's
	// working changes, as git status lists them) rather than to root: the core drops
	// those outside root and makes the rest root-relative, so a workspace below its
	// repository's top reads the right history and shares impact's cache entry.
	topRelative bool
	// budget is the core's time for the whole read (0: its own 60 s).
	budget time.Duration
	paths  []string
}

// companionsCall runs the core's companions read; tests replace it. Set in init, as
// rustcore's flowsCall is, so the call manifest's source scan sees runCompanions.
var companionsCall func(ctx context.Context, req companionsReq) ([]byte, error)

func init() { companionsCall = runCompanions }

// runCompanions runs `changetrack companions`.
func runCompanions(ctx context.Context, req companionsReq) ([]byte, error) {
	args := []string{"companions"}
	if req.head != "" {
		args = append(args, "--head="+req.head)
	}
	if req.cacheOnly {
		args = append(args, "--cache-only")
	}
	if req.topRelative {
		args = append(args, "--top-relative")
	}
	if req.budget > 0 {
		args = append(args, "--timeout-ms="+strconv.FormatInt(req.budget.Milliseconds(), 10))
	}
	args = append(append(args, "--", req.root), req.paths...)
	return rustcore.RunChangetrack(ctx, args...)
}

// companionsUnavailable is the member an answer carries when the read itself failed.
func companionsUnavailable(reason string) map[string]any {
	return map[string]any{"basis": "history", "status": "unavailable", "reason": reason, "companions": []any{}}
}

// companionsSkipped is the member for a change set past maxCompanionPaths.
func companionsSkipped(n int) map[string]any {
	return map[string]any{"basis": "history", "status": "skipped", "paths": n, "companions": []any{},
		"reason": "the change set has more than 50 paths"}
}

// readCompanions asks the core for impact's companions (root-relative paths, read now
// within companionsBudget) and returns the member's value: the core's answer, or an
// unavailable one with the reason.
func readCompanions(ctx context.Context, root, headRev string, paths []string) any {
	if len(paths) > maxCompanionPaths {
		return companionsSkipped(len(paths))
	}
	ctx, cancel := context.WithTimeout(ctx, companionsTimeout)
	defer cancel()
	out, err := companionsCall(ctx, companionsReq{root: root, head: headRev, budget: companionsBudget, paths: paths})
	if err != nil {
		if errors.Is(err, rustcore.ErrNotResident) {
			return map[string]any{"basis": "history", "status": "not_cached", "companions": []any{},
				"reason": "no resident core worker holds the companions cache"}
		}
		return companionsUnavailable(err.Error())
	}
	if !json.Valid(out) {
		return companionsUnavailable("the core's companions answer is not JSON")
	}
	return json.RawMessage(stripPassCounters(out))
}

// stripPassCounters drops the core's per-call pass counters from a companions answer:
// they describe the call, not the history, and a cached answer would otherwise carry
// the counters of the call that asked for it.
func stripPassCounters(out []byte) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(out, &m) != nil {
		return out
	}
	if _, ok := m["pass_counters"]; !ok {
		return out
	}
	delete(m, "pass_counters")
	b, err := json.Marshal(m)
	if err != nil {
		return out
	}
	return b
}

// withMember sets key on a JSON object result, or returns it unchanged when it is not
// one.
func withMember(raw json.RawMessage, key string, value any) json.RawMessage {
	var res map[string]json.RawMessage
	if json.Unmarshal(raw, &res) != nil || res == nil {
		return raw
	}
	b, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	res[key] = b
	out, err := json.Marshal(res)
	if err != nil {
		return raw
	}
	return out
}

// WithChangeCompanions attaches companions to an impact scope= result: the history of
// the diff's changed files, read before the change (the diff's old side: HEAD for a
// working-tree or index scope, base for compare, the first parent for commit, the merge
// base for range), so a commit's own co-changes never vouch for themselves. A
// summary_only call, a result that lists no changed file, and one that is not a
// diff-scope answer are returned unchanged.
func WithChangeCompanions(ctx context.Context, dataDir, workspaceID string, summaryOnly bool, raw json.RawMessage) json.RawMessage {
	if summaryOnly {
		return raw
	}
	var res struct {
		Scope        string `json:"scope"`
		Head         string `json:"head"`
		Base         string `json:"base"`
		MergeBase    string `json:"merge_base"`
		ChangedTotal *int   `json:"changed_files_total"`
		ChangedFiles []struct {
			Path string `json:"path"`
		} `json:"changed_files"`
	}
	if json.Unmarshal(raw, &res) != nil || res.ChangedTotal == nil || *res.ChangedTotal == 0 {
		return raw
	}
	if *res.ChangedTotal > maxCompanionPaths {
		return withMember(raw, "companions", companionsSkipped(*res.ChangedTotal))
	}
	var rev string
	switch res.Scope {
	case "compare":
		rev = res.Base
	case "commit":
		if res.Head != "" {
			rev = res.Head + "^"
		}
	case "range":
		rev = res.MergeBase
	default:
		rev = res.Head
	}
	if rev == "" {
		return withMember(raw, "companions", companionsUnavailable("the diff's old side has no commit to read history from"))
	}
	root, _, err := resolveChangeRootCtx(ctx, dataDir, workspaceID)
	if err != nil {
		return withMember(raw, "companions", companionsUnavailable("workspace root unavailable: "+err.Error()))
	}
	paths := make([]string, 0, len(res.ChangedFiles))
	for _, f := range res.ChangedFiles {
		paths = append(paths, f.Path)
	}
	return withMember(raw, "companions", readCompanions(ctx, root, rev, paths))
}

// WithSymbolCompanions attaches companions to an impact symbol= result: the history of
// the files that define the target, at HEAD. A summary_only call, a target that did not
// resolve to a file, and a result that is not a graph answer are returned unchanged.
func WithSymbolCompanions(ctx context.Context, dataDir, workspaceID string, summaryOnly bool, raw json.RawMessage) json.RawMessage {
	if summaryOnly {
		return raw
	}
	var res struct {
		DefinedIn []string `json:"defined_in"`
	}
	if json.Unmarshal(raw, &res) != nil || len(res.DefinedIn) == 0 {
		return raw
	}
	root, _, err := resolveChangeRootCtx(ctx, dataDir, workspaceID)
	if err != nil {
		return withMember(raw, "companions", companionsUnavailable("workspace root unavailable: "+err.Error()))
	}
	return withMember(raw, "companions", readCompanions(ctx, root, "", cleanPaths(res.DefinedIn)))
}

// LikelyMissed is ground's likely_missed: the top companions of the working changes,
// read from the resident cache only.
type LikelyMissed struct {
	Basis  string `json:"basis"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	// Companions are the first likelyMissedTop, as the core ranks them.
	Companions []json.RawMessage `json:"companions"`
	// Total is how many the core listed (at most 10); impact scope= lists them all.
	Total int `json:"total"`
}

// companionsFills holds the fills in flight, by root, head and change set.
var companionsFills sync.Map

// likelyMissed reads the working changes' companions at head from the resident cache.
// paths are the working changes as git status lists them, relative to the repository's
// top level (the core scopes them to root). It never starts Git: the lookup is
// cache-only on a live worker (no worker, no lookup), and a miss starts one background
// fill per (root, head, change set), on the worker only, for a later ground to read.
func likelyMissed(ctx context.Context, root, head string, paths []string) *LikelyMissed {
	if len(paths) == 0 {
		return nil
	}
	lm := &LikelyMissed{Basis: "history", Companions: []json.RawMessage{}}
	if len(paths) > maxCompanionPaths {
		lm.Status, lm.Reason = "skipped", "the change set has more than 50 paths"
		return lm
	}
	if head == "" {
		lm.Status, lm.Reason = "unavailable", "HEAD is unknown (no commit, or drift could not read it)"
		return lm
	}
	out, err := companionsCall(rustcore.WithResidentOnly(ctx),
		companionsReq{root: root, head: head, cacheOnly: true, topRelative: true, paths: paths})
	if err != nil {
		lm.Status = "not_cached"
		if errors.Is(err, rustcore.ErrNotResident) {
			lm.Reason = "no resident core worker holds the companions cache"
		} else {
			lm.Reason = "the cache lookup failed: " + err.Error()
		}
		return lm
	}
	var ans struct {
		Status     string            `json:"status"`
		Reason     string            `json:"reason"`
		Companions []json.RawMessage `json:"companions"`
	}
	if json.Unmarshal(out, &ans) != nil || ans.Status == "" {
		lm.Status, lm.Reason = "unavailable", "the core's companions answer is not readable"
		return lm
	}
	lm.Status, lm.Reason, lm.Total = ans.Status, ans.Reason, len(ans.Companions)
	lm.Companions = append(lm.Companions, ans.Companions[:min(len(ans.Companions), likelyMissedTop)]...)
	if ans.Status == "not_cached" {
		lm.Reason = "not read yet: a background fill started; impact scope= reads them now"
		fillCompanions(root, head, paths)
	}
	return lm
}

// fillCompanions reads paths' companions at head on the resident worker in the
// background, so the worker's cache holds them for the next ground. One fill runs per
// key at a time; none runs without a live worker.
func fillCompanions(root, head string, paths []string) {
	key := root + "\x00" + head + "\x00" + strings.Join(paths, "\x00")
	if _, busy := companionsFills.LoadOrStore(key, struct{}{}); busy {
		return
	}
	go func() {
		defer companionsFills.Delete(key)
		ctx, cancel := context.WithTimeout(rustcore.WithResidentOnly(context.Background()), companionsFillTimeout)
		defer cancel()
		_, _ = companionsCall(ctx, companionsReq{root: root, head: head, topRelative: true, paths: paths})
	}()
}
