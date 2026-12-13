package workspaceops

import (
	"fmt"
	"math"
	"strings"
)

// Vector distance metrics (WS-N9). The item requires ANY typed filter/metric surface to
// parse an exhaustive enum before doing the work, refuse an unknown value with a
// structured invalid-input error, and map a raw distance/similarity to a score with a
// mapping that is MONOTONIC and METRIC-SPECIFIC. That is the counter-example mem0
// shipped: `1 - distance` on unbounded euclidean went negative and inverted the
// ranking, because one mapping was assumed for a metric whose range it did not fit.
//
// The three metrics the vector lanes of xMustard use are the closed set:
//
//   cosine    similarity in [-1, 1]; score = (sim + 1) / 2, strictly increasing.
//   dot       unbounded inner product; score = 1/2 + x/(2(1+|x|)), strictly increasing.
//   euclidean unbounded L2 distance; score = 1/(1+d), strictly decreasing.
//
// Every score is in [0, 1] and larger means nearer, whatever the metric's own sign and
// range, so one ranking can order hits from any metric without a lane assuming a bound
// it does not have. Because all three are strictly monotone readings of the ONE cosine
// the lanes compute, the ORDER is the same under every metric: `metric=` selects how the
// fuzzy score is MAPPED and REPORTED (`scores.fuzzy`, the reason), not a different
// ranking. That mapping is the rank-key the fuzzy lane sorts by, so a monotone transform
// preserves it.

// DistanceMetric is one of the vector metrics the search lanes compute.
type DistanceMetric string

const (
	// MetricCosine is cosine similarity of two vectors (the default; OpenAI-compatible
	// embeddings are L2-normalized, so it is also their dot product).
	MetricCosine DistanceMetric = "cosine"
	// MetricDot is the raw inner product, which is unbounded.
	MetricDot DistanceMetric = "dot"
	// MetricEuclidean is the L2 (euclidean) distance, which is unbounded.
	MetricEuclidean DistanceMetric = "euclidean"
)

// DistanceMetrics is the closed set, in documentation order.
var DistanceMetrics = []string{string(MetricCosine), string(MetricDot), string(MetricEuclidean)}

// ParseDistanceMetric reads a metric argument. "" (no metric named) is the default
// cosine; anything else outside the closed set is ErrInvalidInput, never a silent
// fallback to cosine — a request that asked for a metric the lane does not have is a
// refusal, not a different answer.
func ParseDistanceMetric(raw string) (DistanceMetric, error) {
	text := strings.ToLower(strings.TrimSpace(raw))
	if text == "" {
		return MetricCosine, nil
	}
	for _, m := range []DistanceMetric{MetricCosine, MetricDot, MetricEuclidean} {
		if text == string(m) {
			return m, nil
		}
	}
	return "", fmt.Errorf("metric %q is not one of %s: %w", raw, strings.Join(DistanceMetrics, ", "), ErrInvalidInput)
}

// ValueFromCosine is the metric's own raw value when a lane computed the cosine of two
// L2-normalized vectors (what the fuzzy and neural lanes actually have). For normalized
// vectors the inner product IS the cosine, and the euclidean distance is
// `sqrt(2 - 2*cos)`, so three metrics are three readings of ONE computation. Clamping
// keeps floating-point noise from leaving a metric's domain.
func (m DistanceMetric) ValueFromCosine(cos float64) float64 {
	cos = math.Max(-1, math.Min(1, cos))
	if m == MetricEuclidean {
		return math.Sqrt(math.Max(0, 2-2*cos))
	}
	return cos
}

// ScoreRaw maps a raw value of THIS metric to [0,1] with the metric's own monotone
// direction: a similarity and an inner product increase, a distance decreases.
func (m DistanceMetric) ScoreRaw(raw float64) float64 {
	switch m {
	case MetricCosine:
		return ScoreFromSimilarity(raw)
	case MetricDot:
		return ScoreFromDot(raw)
	case MetricEuclidean:
		return ScoreFromDistance(raw)
	}
	// A parsed metric is one of the three above; refusing to guess keeps the mapping
	// metric-specific even if a value is ever added.
	return 0
}

// ScoreFromSimilarity maps a cosine similarity in [-1, 1] to [0, 1], strictly
// increasing: -1 (opposite) is 0, 0 (orthogonal) is 1/2 and 1 (identical) is 1.
func ScoreFromSimilarity(sim float64) float64 {
	return (math.Max(-1, math.Min(1, sim)) + 1) / 2
}

// ScoreFromDot maps an unbounded inner product to [0, 1], strictly increasing and
// symmetric about 0, so a large positive product never outranges the scale and a large
// negative one never goes below it.
func ScoreFromDot(dot float64) float64 {
	return 0.5 + 0.5*(dot/(1+math.Abs(dot)))
}

// ScoreFromDistance maps an unbounded distance to [0, 1], strictly decreasing: 0 is 1
// and a growing distance approaches 0 but never inverts.
func ScoreFromDistance(d float64) float64 {
	return 1 / (1 + math.Abs(d))
}
