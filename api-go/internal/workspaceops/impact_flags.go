package workspaceops

import (
	"fmt"
	"maps"
	"math"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"xmustard/api-go/internal/gitdiff"
)

// Impact v2 (WS-35): the query parameters each impact form takes, the core flag each
// becomes, and the check its value must pass. A value out of range is refused, never
// clamped; a parameter of another form is refused too, so a caller never believes a
// filter applied that did not.

// ImpactForm is one shape of an impact read.
type ImpactForm string

const (
	// ImpactBlast is symbol= (blast radius by depth tier).
	ImpactBlast ImpactForm = "symbol"
	// ImpactFile is path= (WS-FIX-05): the files referencing a file's symbols.
	ImpactFile ImpactForm = "path"
	// ImpactTrace is from=&to= (shortest path with per-hop edges).
	ImpactTrace ImpactForm = "trace"
	// ImpactChanges is scope= (the symbols a scoped diff touches, and their dependents).
	ImpactChanges ImpactForm = "scope"
	// ImpactSinceIndex is the no-argument read: changes since the index baseline.
	ImpactSinceIndex ImpactForm = "since_index"
)

// ImpactOrders are the tier orders impact takes (C-WEIGHTED): path, the default, sorts
// each tier by (path, line, name); score sorts it by the walk's score first.
var ImpactOrders = []string{"path", "score"}

// RelationTypes are the relation types impact walks (PAR-IMP-01's edge kinds).
var RelationTypes = []string{"CALLS", "IMPORTS", "EXTENDS", "IMPLEMENTS", "USES", "ACCESSES", "HAS_METHOD", "HAS_PROPERTY"}

// OccurrenceOps are the operations impact op= names on a symbol (PAR-IMP-03): the
// references to it, the definitions of it, and the types implementing it. It refines
// the blast form and never selects a form of its own.
var OccurrenceOps = []string{"refs", "definition", "implementations"}

// PlanOps are the operations impact op= names on a symbol that answer a read-only
// refactor plan instead of an occurrence list (WS-59f, PAR-IMP-09): a rename's planned
// edits or a delete's blocking references. xMustard never applies an edit. Like the
// occurrence operations they refine the blast form and never select a form of their own.
var PlanOps = []string{"rename", "delete"}

// ImpactOps is every value impact op= accepts: the occurrence reads (WS-59d) followed by
// the plan reads (WS-59f). It is the enum the tool advertises and the API validates
// against, so the two can never disagree about which operations exist.
var ImpactOps = append(append([]string{}, OccurrenceOps...), PlanOps...)

// ChangeScopes are the scope names (gitdiff's vocabulary; workspace is all).
var ChangeScopes = func() []string {
	names := make([]string, len(gitdiff.Scopes))
	for i, s := range gitdiff.Scopes {
		names[i] = s.Name
	}
	return names
}()

type impactParam struct {
	param, flag string
	check       func(string) error
}

func intIn(lo, hi int) func(string) error {
	return func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			return fmt.Errorf("must be a whole number from %d to %d", lo, hi)
		}
		return nil
	}
}

func oneOf(values ...string) func(string) error {
	return func(v string) error {
		for _, ok := range values {
			if v == ok {
				return nil
			}
		}
		return fmt.Errorf("must be one of %s", strings.Join(values, ", "))
	}
}

func listOf(values ...string) func(string) error {
	one := oneOf(values...)
	return func(v string) error {
		for _, e := range strings.Split(v, ",") {
			if err := one(strings.ToUpper(strings.TrimSpace(e))); err != nil {
				return err
			}
		}
		return nil
	}
}

func unitInterval(v string) error {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || f < 0 || f > 1 {
		return fmt.Errorf("must be a number from 0 to 1")
	}
	return nil
}

func boolean(v string) error { return oneOf("true", "false")(v) }

// planName bounds a proposed name (WS-59f): a caller names an identifier, so a blank
// name, a newline or a value past the length cap is refused rather than written into a
// plan. A NUL byte would also corrupt a path or a file a caller later edits with it.
func planName(v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("must name something to rename to")
	}
	if len(v) > 256 {
		return fmt.Errorf("must be at most 256 bytes")
	}
	if strings.ContainsAny(v, "\n\r\x00") {
		return fmt.Errorf("must be a single name, without a line break or NUL")
	}
	return nil
}

// notBlank refuses a blank value; a cursor's own shape is checked by the codec that
// signs it, which names the cursor rather than this argument.
func notBlank(v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("must not be blank")
	}
	return nil
}

// checkoutPath takes an absolute path: a relative one would resolve against the core
// process's working directory.
func checkoutPath(v string) error {
	if len(v) > 4096 || strings.ContainsRune(v, 0) || !filepath.IsAbs(v) {
		return fmt.Errorf("is not an absolute path")
	}
	return nil
}

// cursorParam lists cursor= as an argument the blast and diff-scope forms accept, so
// the form tables decide whether a cursor applies. It is never forwarded as a core flag
// (ResolveImpactCursor deletes it before ImpactFlags runs and leaves the offset it
// names); the flag name here is only the parameter's identity in a refusal message.
var cursorParam = impactParam{"cursor", "cursor", func(string) error { return nil }}

// MaxImpactOffset is the last page position the impact forms accept. The cursor signer
// refuses to name one beyond it (ImpactCursor), because a cursor the next request
// cannot follow is worse than none: the validator and the signer read this one
// constant, so the two can never disagree (WS-59e-r5-2).
const MaxImpactOffset = 50_000

// maxOccurrenceOffset is the last occurrence page position the core can report. It is
// the core's own bound (index::occurrences::MAX_OCCURRENCES), and the signer refuses to
// name a position beyond it, for the reason MaxImpactOffset gives: a cursor the next
// request's flag parser would refuse is worse than none. The core emits next_cursor only
// while its end is strictly below this, so a position equal to it is unreachable and is
// refused too (ocr-review:2).
const maxOccurrenceOffset = 5_000

var (
	walkParams = []impactParam{
		{"relation_types", "relation-types", listOf(RelationTypes...)},
		{"min_confidence", "min-confidence", unitInterval},
		{"include_tests", "include-tests", boolean},
	}
	pageParams = []impactParam{
		{"limit", "limit", intIn(1, 500)},
		{"offset", "offset", intIn(0, MaxImpactOffset)},
		{"summary_only", "summary-only", boolean},
		{"timeout_ms", "timeout-ms", intIn(1, 60_000)},
		// order (C-WEIGHTED) sorts each depth tier: path (the default) or score.
		{"order", "order", oneOf(ImpactOrders...)},
	}
	// occurrenceParams (PAR-IMP-03): op= refines the blast form and the cursor pages
	// the occurrence list it returns. Neither reaches the tier walk, and both come
	// first so the core reads them before the walk's own arguments.
	occurrenceParams = []impactParam{
		{"op", "op", oneOf(ImpactOps...)},
		{"cursor", "cursor", notBlank},
		// new_name is rename's own argument (WS-59f): a proposed name the plan writes,
		// never sent to the core as a flag (the plan read is this process's), so it is
		// validated here and carried beside op=. It is not a plan target: it shapes an
		// edit, not a form.
		{"new_name", "new-name", planName},
	}
	impactParams = map[ImpactForm][]impactParam{
		ImpactBlast: concat(occurrenceParams, walkParams, pageParams, []impactParam{
			{"depth", "max-depth", intIn(1, 32)},
			{"direction", "direction", oneOf("upstream", "downstream")},
			cursorParam,
		}),
		ImpactTrace: concat(walkParams, []impactParam{{"depth", "max-depth", intIn(1, 30)}}),
		// the legacy file-level walk takes no filters; its core takes depth positionally
		ImpactFile: {{"depth", "max-depth", intIn(1, 4)}},
		ImpactChanges: concat(walkParams, pageParams, []impactParam{
			{"depth", "max-depth", intIn(1, 32)},
			{"scope", "scope", oneOf(ChangeScopes...)},
			{"base", "base", gitdiff.CheckRef},
			{"head", "head", gitdiff.CheckRef},
			{"worktree", "worktree", checkoutPath},
			{"symbols", "symbols", intIn(1, 500)},
			cursorParam,
		}),
		ImpactSinceIndex: nil,
	}
)

func concat(lists ...[]impactParam) []impactParam {
	var out []impactParam
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

// impactTargets are the arguments that name a form's targets: the core takes them as
// positional arguments, not flags, so CheckImpactRequest strips them.
var impactTargets = map[ImpactForm][]string{ImpactBlast: {"symbol"}, ImpactFile: {"path"}, ImpactTrace: {"from", "to"}}

// ImpactFormOf picks the impact read params name: from and to together are a trace,
// symbol a blast radius, path a file's, scope a diff-to-symbol read, and none of them
// the changes since the index baseline. from or to alone is refused; two targets are
// refused by CheckImpactRequest, since each form's table lacks the others'.
func ImpactFormOf(params map[string]string) (ImpactForm, error) {
	from, to := params["from"] != "", params["to"] != ""
	switch {
	case from != to:
		return "", fmt.Errorf("a trace needs both from and to: %w", ErrInvalidInput)
	case from:
		return ImpactTrace, nil
	case params["symbol"] != "":
		return ImpactBlast, nil
	case params["path"] != "":
		return ImpactFile, nil
	case params["scope"] != "":
		return ImpactChanges, nil
	}
	return ImpactSinceIndex, nil
}

// CheckImpactRequest picks the form of an impact request and checks every parameter
// against it, so a request is refused whole before any core runs. It returns the form
// and the parameters less the form's targets (the ImpactFlags input). A cursor= is
// resolved into the offset it names by ResolveImpactCursor before this runs, so this
// sees one page position, not two.
func CheckImpactRequest(params map[string]string) (ImpactForm, map[string]string, error) {
	form, err := ImpactFormOf(params)
	if err != nil {
		return "", nil, err
	}
	rest := maps.Clone(params)
	for _, k := range impactTargets[form] {
		delete(rest, k)
	}
	if _, err := ImpactFlags(form, rest); err != nil {
		return "", nil, err
	}
	return form, rest, nil
}

// ResolveImpactCursor turns one impact request's cursor= into the offset the page
// continues from, so the core takes one page position (--offset) and cursor= and
// offset= can never disagree. The cursor is signed for the ranking the caller's own
// arguments describe, so a cursor from another ranking, another form or another
// workspace is refused here. A request with both is refused too: one names the
// position twice. The cursor is deleted from params, so it never reaches the core as a
// flag. An absent cursor is the first page; one that is present but empty is refused,
// because silently treating it as the first page would answer a malformed cursor with
// the wrong page instead of an error.
func ResolveImpactCursor(workspaceID string, q url.Values, params map[string]string) error {
	cursor := params["cursor"]
	if cursor == "" {
		if _, given := q["cursor"]; given {
			return fmt.Errorf("cursor is empty: pass the next_cursor of the previous page, or leave cursor out for the first: %w", ErrInvalidInput)
		}
		return nil
	}
	if params["offset"] != "" {
		return fmt.Errorf("cursor and offset both name the page position: %w", ErrInvalidInput)
	}
	if _, given := q["offset"]; given {
		// An offset given but empty names no position, and silently letting the cursor
		// supply one would answer a request the caller wrote twice.
		return fmt.Errorf("offset is empty: give it a page position or leave it out to use cursor: %w", ErrInvalidInput)
	}
	offset, err := DecodeImpactCursor(workspaceID, q, cursor)
	if err != nil {
		return err
	}
	delete(params, "cursor")
	params["offset"] = strconv.Itoa(offset)
	return nil
}

// impactParamNames is every parameter any form takes, the forms' own targets
// (impactTargets) included: a caller strips its form's before ImpactFlags.
func impactParamNames() map[string]bool {
	names := map[string]bool{}
	for _, targets := range impactTargets {
		for _, t := range targets {
			names[t] = true
		}
	}
	for _, table := range impactParams {
		for _, p := range table {
			names[p.param] = true
		}
	}
	return names
}

// ImpactFlags checks params against form and returns the core flags, in the table's
// order. A parameter of another form, or a value that fails its check, is
// ErrInvalidInput. A cursor= is not a flag and is not read here; CheckImpactRequest
// decodes it into the offset it names and drops it before it gets this far.
func ImpactFlags(form ImpactForm, params map[string]string) ([]string, error) {
	table, known := impactParams[form]
	if !known {
		return nil, fmt.Errorf("unknown impact form %q: %w", form, ErrInvalidInput)
	}
	takes := map[string]bool{}
	for _, p := range table {
		takes[p.param] = true
	}
	for name := range impactParamNames() {
		if params[name] != "" && !takes[name] {
			return nil, fmt.Errorf("%s does not apply to impact %s: %w", name, form, ErrInvalidInput)
		}
	}
	if err := checkOccurrenceArgs(form, params); err != nil {
		return nil, err
	}
	var out []string
	for _, p := range table {
		v := params[p.param]
		if v == "" {
			continue
		}
		if err := p.check(v); err != nil {
			return nil, fmt.Errorf("%s %q %v: %w", p.param, v, err, ErrInvalidInput)
		}
		out = append(out, "--"+p.flag+"="+v)
	}
	if form == ImpactChanges {
		if err := gitdiff.CheckScope(params["scope"], params["base"], params["head"]); err != nil {
			return nil, fmt.Errorf("%v: %w", err, ErrInvalidInput)
		}
	}
	return out, nil
}

// checkOccurrenceArgs refuses a cursor beside the tier paging it would shadow. Both the
// tiers and the occurrences page with a cursor (WS-59e gave the tiers one, WS-59d the
// occurrences), and each is signed with its own key over its own ranking, so a cursor and
// an offset on one request name two different lists and one of them would be ignored. A
// refused pair is never silently resolved (§5.1 rule 7).
//
// It also keeps new_name on the operation that reads it (WS-59f): only op=rename writes
// a new name, so a new_name beside any other operation, or beside no operation, is
// refused rather than carried into a result that has no `new` member to hold it.
func checkOccurrenceArgs(form ImpactForm, params map[string]string) error {
	if form != ImpactBlast {
		return nil
	}
	if newName := params["new_name"]; newName != "" && params["op"] != "rename" {
		return fmt.Errorf("new_name applies only to op=rename, not op=%q: %w", params["op"], ErrInvalidInput)
	}
	if params["cursor"] == "" || params["offset"] == "" {
		return nil
	}
	return fmt.Errorf("cursor and offset page different lists; pass one: %w", ErrInvalidInput)
}
