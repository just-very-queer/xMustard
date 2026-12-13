package workspaceops

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"xmustard/api-go/internal/govstore"
)

// WS-N9: an exhaustive operator/metric enum refused out of the closed set, and a
// metric-specific, monotone score mapping. This file holds both property tests.

// Every supported operator filters correctly on both a scalar and a declared-list
// field. The table is the contract: a new operator must add its row here.
func TestEverySupportedOperatorFiltersCorrectly(t *testing.T) {
	entry := govstore.RankEntry{
		ID: "e1", Kind: "decision", Topic: "api/auth", Tier: "", Author: "Alice",
		Tags: []string{"security", "tokens"}, Paths: []string{"api-go/auth.go", "api-go/db.go"},
	}
	for _, tc := range []struct {
		filter string
		want   bool
	}{
		// scalar eq/ne
		{"kind:eq:decision", true},
		{"kind:ne:gotcha", true},
		{"by:eq:alice", true}, // a by comparison ignores case
		{"by:eq:Alice", true},
		{"by:ne:bob", true},
		{"topic:eq:api/auth", true},
		{"topic:ne:api/auth", false},
		// a stored entry with no tier is deferred
		{"tier:eq:deferred", true},
		{"tier:ne:core", true},
		// tier is case-folded to the stored spelling, so a caller's CORE matches core
		{"tier:in:CORE,deferred", true},
		{"tier:nin:CORE", true}, // deferred (the entry's empty tier) is not core
		{"tier:eq:core", false},
		// scalar in/nin
		{"kind:in:gotcha,decision", true},
		{"kind:in:gotcha,workflow", false},
		{"kind:nin:gotcha,workflow", true},
		{"kind:nin:decision,workflow", false},
		// a declared list's eq/ne test one value's membership
		{"tag:eq:security", true},
		{"tag:ne:security", false},
		{"tag:ne:perf", true},
		{"path:eq:api-go/auth.go", true},
		{"path:ne:api-go/auth.go", false},
		// a declared list's in/nin test whether any value is held
		{"tag:in:perf,security", true},
		{"tag:in:perf,scale", false},
		{"tag:nin:perf,scale", true},
		{"tag:nin:security,scale", false},
	} {
		filters, err := ParseMemoryFilters([]string{tc.filter})
		if err != nil {
			t.Fatalf("%q: %v", tc.filter, err)
		}
		if got := filters[0].Match(entry); got != tc.want {
			t.Errorf("%q matched %v, want %v", tc.filter, got, tc.want)
		}
	}
	// eq takes exactly one value: a list there would silently pick the first, so a
	// multi-value eq is refused rather than narrowed.
	if _, err := ParseMemoryFilters([]string{"kind:eq:decision,gotcha"}); !IsInvalidInput(err) {
		t.Fatalf("a multi-value eq: %v", err)
	}
}

// An operator outside the closed set is a structured invalid-input error, never a
// filter that matches everything (the mem0 failure this item exists to prevent).
func TestAnUnknownFilterOperatorIsRefused(t *testing.T) {
	for _, raw := range []string{
		"kind:gt:decision", "kind:lte:decision", "kind:like:dec%", "kind:exists:x",
	} {
		if _, err := ParseMemoryFilters([]string{raw}); !IsInvalidInput(err) {
			t.Fatalf("%q: want an operator refusal, got %v", raw, err)
		}
	}
	// the exact wording names the closed set, so an agent can correct itself
	_, err := ParseMemoryFilters([]string{"kind:gt:decision"})
	if err == nil || !strings.Contains(err.Error(), "eq, ne, in, nin") {
		t.Fatalf("an unknown operator must name the closed set: %v", err)
	}
}

// An unknown field, a malformed shape, an over-long filter, an empty value list and a
// value past its bound are all refusals — a filter is never dropped.
func TestMalformedFiltersAreRefused(t *testing.T) {
	for _, raw := range []string{
		"mood:eq:happy",    // unknown field
		"kind=eq:decision", // not field:operator:value
		"kind:eq",          // missing the value part
		"kind:eq:",         // names no value
		"kind:in:,",        // names no value
		":eq:decision",     // no field
		"kind::decision",   // no operator
		"tier:eq:hot",      // tier's value set is closed: core|deferred
		"tier:in:core,warm",
		"tier:ne:lukewarm",
	} {
		if _, err := ParseMemoryFilters([]string{raw}); !IsInvalidInput(err) {
			t.Errorf("%q: want invalid input, got %v", raw, err)
		}
	}
	// a value past its bound is refused by its own error, naming the bound
	_, err := ParseMemoryFilters([]string{"kind:eq:" + strings.Repeat("x", MaxFilterValueLen+1)})
	if !IsInvalidInput(err) || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("an over-long value: %v", err)
	}
	// an over-long filter itself is refused before it is split
	_, err = ParseMemoryFilters([]string{strings.Repeat("k", MaxFilterLen+1) + ":eq:x"})
	if !IsInvalidInput(err) || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("an over-long filter: %v", err)
	}
	// more filters than one recall reads are refused
	many := make([]string, MaxRecallFilters+1)
	for i := range many {
		many[i] = "kind:eq:decision"
	}
	if _, err := ParseMemoryFilters(many); !IsInvalidInput(err) {
		t.Fatalf("%d filters: %v", len(many), err)
	}
	// an in/nin list past the value cap is refused (the values must be distinct, so the
	// fixture names 40 of them rather than letting a repeat fold the count down)
	list := make([]string, 40)
	for i := range list {
		list[i] = fmt.Sprintf("v%02d", i)
	}
	if _, err := ParseMemoryFilters([]string{"kind:in:" + strings.Join(list, ",")}); !IsInvalidInput(err) {
		t.Fatalf("%d values: %v", len(list), err)
	}
}

// Filters AND across values and a filter's own list is an OR, matching recall's other
// arguments; a duplicate value is folded rather than rejected.
func TestFiltersCombineWithANDAndListsWithOR(t *testing.T) {
	entry := govstore.RankEntry{Kind: "decision", Tags: []string{"security"}}
	for _, tc := range []struct {
		raw  []string
		want bool
	}{
		{[]string{"kind:eq:decision", "tag:in:perf,security"}, true},
		{[]string{"kind:eq:decision", "tag:in:perf,scale"}, false},
		{[]string{"kind:eq:decision", "tag:eq:security,security"}, true}, // de-duplicated to one
	} {
		filters, err := ParseMemoryFilters(tc.raw)
		if err != nil {
			t.Fatalf("%v: %v", tc.raw, err)
		}
		got := true
		for _, f := range filters {
			got = got && f.Match(entry)
		}
		if got != tc.want {
			t.Errorf("%v matched %v, want %v", tc.raw, got, tc.want)
		}
	}
}

// Every metric maps a raw value to [0,1] and is strictly monotone in its own direction:
// a similarity and a dot product increase with the raw value, a distance decreases.
func TestEveryMetricScoreIsMonotone(t *testing.T) {
	raws := map[DistanceMetric][]float64{
		MetricCosine:    {-1, -0.5, 0, 0.25, 0.5, 1},
		MetricDot:       {-100, -1, 0, 1, 100},
		MetricEuclidean: {0, 0.5, 1, 4, 1000},
	}
	for metric, values := range raws {
		prev := math.NaN()
		for i, raw := range values {
			score := metric.ScoreRaw(raw)
			if score < 0 || score > 1 {
				t.Fatalf("%s(%v) = %v, outside [0,1]", metric, raw, score)
			}
			if i == 0 {
				prev = score
				continue
			}
			switch metric {
			case MetricCosine, MetricDot:
				if score <= prev {
					t.Fatalf("%s must increase with its raw value: %v -> %v", metric, prev, score)
				}
			case MetricEuclidean:
				if score >= prev {
					t.Fatalf("%s must decrease with its distance: %v -> %v", metric, prev, score)
				}
			}
			prev = score
		}
	}
}

// The metric's own range is folded exactly onto [0,1], so the endpoints agree and an
// unbounded distance or dot product never leaves the scale (mem0's inversion).
func TestMetricEndpointsAreSpecific(t *testing.T) {
	if got := MetricCosine.ScoreRaw(-1); got != 0 {
		t.Fatalf("cosine(-1) = %v, want 0", got)
	}
	if got := MetricCosine.ScoreRaw(1); got != 1 {
		t.Fatalf("cosine(1) = %v, want 1", got)
	}
	if got := MetricCosine.ScoreRaw(0); got != 0.5 {
		t.Fatalf("cosine(0) = %v, want 0.5", got)
	}
	if got := MetricEuclidean.ScoreRaw(0); got != 1 {
		t.Fatalf("euclidean(0) = %v, want 1", got)
	}
	if got := MetricEuclidean.ScoreRaw(1e300); got > 1e-100 {
		t.Fatalf("a huge distance scored %v, want ~0", got)
	}
	if got := MetricDot.ScoreRaw(1e300); got > 1 || got < 0.999 {
		t.Fatalf("a huge dot scored %v, want just under 1", got)
	}
	if got := MetricDot.ScoreRaw(-1e300); got < 0 || got > 0.001 {
		t.Fatalf("a hugely negative dot scored %v, want just over 0", got)
	}
	if got := MetricDot.ScoreRaw(0); got != 0.5 {
		t.Fatalf("dot(0) = %v, want 0.5", got)
	}
}

// ParseDistanceMetric folds an absent value to cosine and refuses every other value.
func TestParseDistanceMetric(t *testing.T) {
	for _, raw := range []string{"", " ", "cosine", "Cosine", " COSINE "} {
		if m, err := ParseDistanceMetric(raw); err != nil || m != MetricCosine {
			t.Fatalf("parse %q = %q, %v", raw, m, err)
		}
	}
	for _, m := range []DistanceMetric{MetricCosine, MetricDot, MetricEuclidean} {
		if got, err := ParseDistanceMetric(string(m)); err != nil || got != m {
			t.Fatalf("parse %q = %q, %v", m, got, err)
		}
	}
	if _, err := ParseDistanceMetric("manhattan"); !IsInvalidInput(err) || !strings.Contains(err.Error(), "cosine, dot, euclidean") {
		t.Fatalf("an unknown metric: %v", err)
	}
}

// The three metrics read ONE computed cosine: for L2-normalized vectors the dot product
// is the cosine and the euclidean distance is sqrt(2-2*cos), so a lane need not compute
// three similarities. The order must follow the cosine under every metric.
func TestMetricsDeriveFromOneCosineAndKeepItsOrder(t *testing.T) {
	// a raw cosine pair; the metric's raw value is derived from it as the lanes do it
	nearCos, farCos := 0.995, -0.4
	if nearCos <= farCos {
		t.Fatalf("fixture: near cosine %v must beat far %v", nearCos, farCos)
	}
	for _, m := range []DistanceMetric{MetricCosine, MetricDot, MetricEuclidean} {
		ns := m.ScoreRaw(m.ValueFromCosine(nearCos))
		fs := m.ScoreRaw(m.ValueFromCosine(farCos))
		if ns <= fs {
			t.Fatalf("%s: nearer %v must score above farther %v", m, ns, fs)
		}
	}
	for _, m := range []DistanceMetric{MetricCosine, MetricDot, MetricEuclidean} {
		if got := m.ValueFromCosine(nearCos); math.Abs(got-m.ValueFromCosine(nearCos)) > 1e-12 {
			t.Fatalf("%s: value from cosine is not deterministic: %v", m, got)
		}
	}
	if d := MetricEuclidean.ValueFromCosine(nearCos); math.Abs(d-math.Sqrt(2-2*nearCos)) > 1e-12 {
		t.Fatalf("euclidean value %v, want sqrt(2-2cos)", d)
	}
	// a cosine outside [-1,1] is clamped into the metric's domain rather than extrapolated
	if v := MetricCosine.ValueFromCosine(2); v != 1 {
		t.Fatalf("cosine value from an out-of-range cosine %v, want the clamp to 1", v)
	}
	if s := MetricEuclidean.ScoreRaw(3); math.Abs(s-1.0/4.0) > 1e-12 {
		t.Fatalf("euclidean 3-4-5-style distance score = %v, want 1/(1+3)", s)
	}
}

// A revision read has no fuzzy lane (the core answers rev= from revision::search_at and
// scan_at, which never read a metric), so a non-default metric with rev= is refused
// before the core runs rather than accepted and dropped. The default cosine is a no-op
// and composes with rev=, as it does with every mode.
func TestWorkspaceSearchRefusesAMetricWithRev(t *testing.T) {
	for _, metric := range []string{"dot", "euclidean", " DOT "} {
		_, err := workspaceSearch(context.Background(), t.TempDir(), "ws", SearchRequest{Query: "retry", Rev: "HEAD", Metric: metric})
		if !IsInvalidInput(err) || !strings.Contains(err.Error(), "rev= cannot be combined with metric=") {
			t.Fatalf("rev=HEAD metric=%q: %v, want the metric refusal", metric, err)
		}
	}
	// the default passes the metric check: what fails next is the unregistered
	// workspace, not the metric
	for _, metric := range []string{"", "cosine", "Cosine"} {
		_, err := workspaceSearch(context.Background(), t.TempDir(), "ws", SearchRequest{Query: "retry", Rev: "HEAD", Metric: metric})
		if err != nil && strings.Contains(err.Error(), "metric") {
			t.Fatalf("rev=HEAD metric=%q was refused for its metric: %v", metric, err)
		}
	}
}
