package workspaceops

import (
	"fmt"
	"slices"
	"strings"

	"xmustard/api-go/internal/govstore"
)

// Typed recall filters (WS-N9). A filter is `field:operator:value[,value...]`, parsed
// and validated BEFORE any storage or query work. An unknown field, an unknown
// operator, a malformed shape, an empty value list or a value past its bound is
// ErrInvalidInput (a structured 400 over HTTP), never a silently dropped predicate:
// mem0 shipped a filter layer where only `gte`/`lte` were read, so `eq`/`ne`/`in`/`nin`
// were dropped and the query ran UNFILTERED — and in a scoped-memory product a dropped
// `eq` on the scope is a cross-scope read. A filter that cannot be honoured refuses the
// call; it never degrades to unfiltered.
//
// The fields a filter can name are the ones recall already matches without loading an
// entry: `kind`, `topic`, `by` and `tier` are scalars (a `by` comparison ignores case,
// as recall's own does), and `tag` and `path` are the entry's declared lists. Filters
// combine with AND across `filter=` values, as recall's other arguments do; one
// filter's own `in`/`nin` list is an OR.
//
// This travels on the HTTP route of the existing `recall` tool. Over MCP it is the tool's
// Advanced `filter` argument, sent as one repeated `filter=` query parameter per filter
// (`;`-separated, so each keeps its own comma-separated value list); an MCP client that
// sends a filter the parser does not support is refused here, never silently unfiltered.

// Filter operators, the closed set (WS-N9). One table, one predicate: an operator
// added here is an operator the parser accepts and the matcher honours.
const (
	FilterOpEq  = "eq"  // the scalar IS the value; a list HOLDS it
	FilterOpNe  = "ne"  // the scalar is NOT the value; a list does NOT hold it
	FilterOpIn  = "in"  // the scalar IS one of the values; a list HOLDS any of them
	FilterOpNin = "nin" // the scalar is NONE of the values; a list holds NONE of them
)

// FilterOperators is the closed set, in documentation order.
var FilterOperators = []string{FilterOpEq, FilterOpNe, FilterOpIn, FilterOpNin}

// Filter fields, the closed set.
const (
	FilterKind  = "kind"
	FilterTopic = "topic"
	FilterBy    = "by"
	FilterTier  = "tier"
	FilterTag   = "tag"
	FilterPath  = "path"
)

// MemoryFilterFields is the closed set, in documentation order.
var MemoryFilterFields = []string{FilterKind, FilterTag, FilterTopic, FilterPath, FilterBy, FilterTier}

// Filter bounds: how many `filter=` values one recall reads, how long one may be, and
// how many values an in/nin list may name. They bound the per-call validation work, so
// a request cannot make the parser quadratic or the predicate list unbounded.
const (
	MaxRecallFilters  = 16
	maxFilterValues   = 32
	MaxFilterLen      = 512
	MaxFilterValueLen = 512
)

// isFilterOperator reports whether op is one the parser accepts.
func isFilterOperator(op string) bool { return slices.Contains(FilterOperators, op) }

// isFilterField reports whether field is one a filter may name.
func isFilterField(field string) bool { return slices.Contains(MemoryFilterFields, field) }

// MemoryFilter is one parsed, validated typed filter.
type MemoryFilter struct {
	// Field and Operator are from their closed sets.
	Field    string
	Operator string
	// Values are the trimmed, de-duplicated values; exactly one for eq/ne, one or more
	// (up to maxFilterValues) for in/nin.
	Values []string
}

// ParseMemoryFilters parses and validates the raw `filter=` values of one recall.
// Every rejection is ErrInvalidInput: the caller named something the filter layer does
// not support, and filtering by less than it asked for would answer a different
// question.
func ParseMemoryFilters(raw []string) ([]MemoryFilter, error) {
	if len(raw) > MaxRecallFilters {
		return nil, fmt.Errorf("more than %d filters: %w", MaxRecallFilters, ErrInvalidInput)
	}
	out := make([]MemoryFilter, 0, len(raw))
	for _, item := range raw {
		f, err := parseMemoryFilter(item)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// parseMemoryFilter parses one `field:operator:value[,value...]` filter.
func parseMemoryFilter(raw string) (MemoryFilter, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return MemoryFilter{}, fmt.Errorf("a filter is empty: %w", ErrInvalidInput)
	}
	if len(text) > MaxFilterLen {
		return MemoryFilter{}, fmt.Errorf("a filter is longer than %d bytes: %w", MaxFilterLen, ErrInvalidInput)
	}
	parts := strings.SplitN(text, ":", 3)
	if len(parts) != 3 {
		return MemoryFilter{}, fmt.Errorf("filter %q is not field:operator:value: %w", text, ErrInvalidInput)
	}
	field := strings.ToLower(strings.TrimSpace(parts[0]))
	op := strings.ToLower(strings.TrimSpace(parts[1]))
	if !isFilterField(field) {
		return MemoryFilter{}, fmt.Errorf("filter field %q is not one of %s: %w", parts[0],
			strings.Join(MemoryFilterFields, ", "), ErrInvalidInput)
	}
	if !isFilterOperator(op) {
		return MemoryFilter{}, fmt.Errorf("filter operator %q is not one of %s: %w", parts[1],
			strings.Join(FilterOperators, ", "), ErrInvalidInput)
	}
	values, err := filterValues(field, parts[2])
	if err != nil {
		return MemoryFilter{}, err
	}
	// A typed filter opens a fail-closed surface, so a closed-set field is validated like
	// the argument it mirrors: `tier` is core|deferred (normalizeTier), and `kind:eq:hat`
	// would otherwise be absorbed as an empty answer where `tier=hat` is a 400. Refusing an
	// unknown value keeps the two surfaces consistent (WS-N9's closed-enum rule).
	if field == FilterTier {
		for _, v := range values {
			if _, err := normalizeTier(v); err != nil {
				return MemoryFilter{}, fmt.Errorf("filter %q: %w (tier is core or deferred)", text, err)
			}
		}
	}
	// eq/ne compare one value; a list there would silently pick the first, so it is
	// refused exactly as an unknown operator is.
	if (op == FilterOpEq || op == FilterOpNe) && len(values) != 1 {
		return MemoryFilter{}, fmt.Errorf("filter %q: %s takes exactly one value, got %d: %w",
			text, op, len(values), ErrInvalidInput)
	}
	return MemoryFilter{Field: field, Operator: op, Values: values}, nil
}

// filterValues splits, trims and de-duplicates a filter's value list, preserving order.
// A `by` value is lowercased, because recall matches an author case-insensitively, and a
// `tier` value is normalized to the tier recall stores (`core` or `deferred`), so an
// accepted `CORE` compares equal to the stored tier rather than filtering to nothing.
func filterValues(field, raw string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, 1)
	for _, v := range strings.Split(raw, ",") {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if len(v) > MaxFilterValueLen {
			return nil, fmt.Errorf("a filter value is longer than %d bytes: %w", MaxFilterValueLen, ErrInvalidInput)
		}
		switch field {
		case FilterBy:
			v = strings.ToLower(v)
		case FilterTier:
			// validate-don't-guess is the caller's (parseMemoryFilter's) job; here only the
			// spelling is canonicalized, exactly as normalizeTier does for the argument.
			if tier, err := normalizeTier(v); err == nil && tier != "" {
				v = tier
			}
		}
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("filter %q names no value: %w", field, ErrInvalidInput)
	}
	if len(out) > maxFilterValues {
		return nil, fmt.Errorf("filter names more than %d values: %w", maxFilterValues, ErrInvalidInput)
	}
	return out, nil
}

// Match reports whether the entry satisfies the filter. A scalar field is compared as a
// whole; a declared list (tag, path) is tested for membership, so `eq` means "holds it"
// and `ne` "does not hold it".
func (f MemoryFilter) Match(e govstore.RankEntry) bool {
	switch f.Field {
	case FilterKind:
		return f.applyOperator(e.Kind)
	case FilterTopic:
		return f.applyOperator(e.Topic)
	case FilterTier:
		return f.applyOperator(fallbackString(e.Tier, TierDeferred))
	case FilterBy:
		return f.applyOperator(strings.ToLower(strings.TrimSpace(e.Author)))
	case FilterTag:
		return f.applyListOperator(e.Tags)
	case FilterPath:
		return f.applyListOperator(e.Paths)
	}
	// A parsed filter always names a supported field, so this is unreachable; refusing
	// rather than matching everything keeps the fail-closed rule if a field is ever
	// removed from the table without its matcher.
	return false
}

// applyOperator applies the filter's operator to one scalar value.
func (f MemoryFilter) applyOperator(value string) bool {
	in := slices.Contains(f.Values, value)
	switch f.Operator {
	case FilterOpEq, FilterOpIn:
		return in
	case FilterOpNe, FilterOpNin:
		return !in
	}
	return false
}

// applyListOperator applies the filter's operator to one declared list: eq/ne test one
// value's membership, in/nin test whether any of the values is held.
func (f MemoryFilter) applyListOperator(list []string) bool {
	switch f.Operator {
	case FilterOpEq, FilterOpNe:
		held := slices.Contains(list, f.Values[0])
		return held == (f.Operator == FilterOpEq)
	case FilterOpIn:
		return slices.ContainsFunc(f.Values, func(v string) bool { return slices.Contains(list, v) })
	case FilterOpNin:
		return !slices.ContainsFunc(f.Values, func(v string) bool { return slices.Contains(list, v) })
	}
	return false
}
