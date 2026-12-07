package main

import (
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

// WS-N31 benchmark provenance. Every result this executor records names the dataset
// it measured (name, version, commit), the harness revision that measured it, the
// dataset's decontamination window and the contamination check's status. A new result
// without a dataset version is refused; a legacy result stays readable and is labelled
// unversioned/unknown. A stale dataset, an undocumented freshness, a missing or failed
// contamination check and a run outside the decontamination window are all flagged and
// excluded from direct comparison rather than silently compared (OQ-N31: unknown or
// flagged unless documented, never silently compare).
const (
	FreshnessCurrent     = "current"     // the dataset is documented as current
	FreshnessStale       = "stale"       // the dataset is documented as stale
	FreshnessUnknown     = "unknown"     // the dataset documents no freshness: flagged
	FreshnessUnversioned = "unversioned" // a legacy result with no dataset metadata

	ContaminationPassed  = "passed"  // the dataset's contamination check passed
	ContaminationFailed  = "failed"  // it ran and found contamination
	ContaminationNotRun  = "not_run" // it was not run: flagged
	ContaminationUnknown = "unknown" // the result records no check: flagged

	// commitUnrecorded marks a corpus whose revision could not be resolved: it is not
	// a git checkout and the corpus declares no commit.
	commitUnrecorded = "unrecorded"
	// commitDirtySuffix marks corpus bytes that differ from the resolved commit.
	commitDirtySuffix = "-dirty"
)

var (
	datasetFreshnessValues    = []string{FreshnessCurrent, FreshnessStale}
	contaminationCheckValues  = []string{ContaminationPassed, ContaminationFailed, ContaminationNotRun}
	datasetProvenanceMaxField = 256
)

// DatasetProvenance is the dataset block of a corpus and the same block as recorded in
// eval.json and report.json. It carries yaml and json tags so one type serves the
// corpus author, the manifest and the report.
type DatasetProvenance struct {
	Name    string `yaml:"name" json:"name"`
	Version string `yaml:"version" json:"version,omitempty"`
	// Commit is the dataset revision as the corpus declares it. When the corpus omits
	// it, the loader records the revision of the checkout the corpus was read from
	// (with "-dirty" when its bytes differ from that commit) or "unrecorded". The
	// byte-level pin the harness enforces is corpus_sha256, re-hashed during the run.
	Commit         string `yaml:"commit,omitempty" json:"commit,omitempty"`
	Freshness      string `yaml:"freshness,omitempty" json:"freshness"`
	FreshnessBasis string `yaml:"freshness_basis,omitempty" json:"freshness_basis,omitempty"`
	// StaleSince is the date the dataset was last current, required with
	// `freshness: stale` so a stale label names a date a later tool can read, not only
	// a sentence in freshness_basis.
	StaleSince      string                 `yaml:"stale_since,omitempty" json:"stale_since,omitempty"`
	Decontamination *DecontaminationWindow `yaml:"decontamination,omitempty" json:"decontamination,omitempty"`
}

// DecontaminationWindow is when a result on this dataset can be trusted: results
// produced before window_start used unpublished data, and results after window_end
// may come from a model trained on it.
type DecontaminationWindow struct {
	WindowStart string `yaml:"window_start" json:"window_start,omitempty"`
	WindowEnd   string `yaml:"window_end,omitempty" json:"window_end,omitempty"`
	// Check is the contamination check's status: passed, failed or not_run.
	Check     string `yaml:"contamination_check" json:"contamination_check,omitempty"`
	CheckedAt string `yaml:"checked_at,omitempty" json:"checked_at,omitempty"`
	Method    string `yaml:"method,omitempty" json:"method,omitempty"`
}

// normalized returns the block with the documented defaults applied: a block that does
// not name a version is unversioned (legacy), and an undocumented freshness is
// "unknown" (flagged), never assumed current.
func (d DatasetProvenance) normalized() DatasetProvenance {
	if !d.Versioned() {
		d.Freshness = FreshnessUnversioned
		d.StaleSince = ""
		return d
	}
	if strings.TrimSpace(d.Freshness) == "" {
		d.Freshness = FreshnessUnknown
	}
	return d
}

// Versioned reports whether the block names all three of the contract's dataset
// fields. Only a versioned result may be compared directly.
func (d DatasetProvenance) Versioned() bool {
	return strings.TrimSpace(d.Name) != "" && strings.TrimSpace(d.Version) != "" && isDatasetCommit(strings.TrimSpace(d.Commit))
}

// label names the dataset in warnings: "name version", or "unversioned".
func (d DatasetProvenance) label() string {
	if !d.Versioned() {
		return "unversioned"
	}
	return d.Name + " " + d.Version
}

// validate checks the block. required says a new (v2) corpus must state it; a v1
// corpus may omit it entirely, but a block that is present must be complete and well
// formed. Every problem in the block is reported, not only the first.
func (d DatasetProvenance) validate(required bool) []error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	absent := strings.TrimSpace(d.Name) == "" && strings.TrimSpace(d.Version) == "" &&
		(strings.TrimSpace(d.Commit) == "" || strings.TrimSpace(d.Commit) == commitUnrecorded) &&
		d.Decontamination == nil && strings.TrimSpace(d.Freshness) == "" && strings.TrimSpace(d.StaleSince) == ""
	if absent {
		if required {
			add("dataset is required: name, version and commit (WS-N31); a new result without a dataset version is refused. A decontamination window with a contamination check is also required for direct comparison")
		}
		return errs
	}
	field := func(name, v string, must bool) {
		if strings.TrimSpace(v) == "" {
			if must {
				add("dataset.%s is required", name)
			}
			return
		}
		if len(v) > datasetProvenanceMaxField || strings.ContainsAny(v, "\n\r\t") {
			add("dataset.%s must be a single line of at most %d bytes", name, datasetProvenanceMaxField)
		}
	}
	field("name", d.Name, required)
	field("version", d.Version, required)
	field("commit", d.Commit, required || d.Freshness != "" || d.Decontamination != nil)
	// "unrecorded" is the loader's marker for a checkout with no resolvable commit: it
	// is a recorded value, but it cannot satisfy a new result's required commit.
	if d.Commit == commitUnrecorded && required {
		add("dataset.commit is required: no git revision was resolvable here, so the corpus must declare it")
	}
	if strings.TrimSpace(d.Commit) != "" && d.Commit != commitUnrecorded && !isDatasetCommit(d.Commit) {
		add("dataset.commit must be a full 40-character commit id (optionally with %q), got %q", commitDirtySuffix, d.Commit)
	}
	if strings.TrimSpace(d.Freshness) != "" && !slices.Contains(datasetFreshnessValues, d.Freshness) && d.Freshness != FreshnessUnknown {
		add("dataset.freshness must be one of %v, got %q", datasetFreshnessValues, d.Freshness)
	}
	if d.Freshness == FreshnessCurrent || d.Freshness == FreshnessStale {
		if strings.TrimSpace(d.FreshnessBasis) == "" {
			add("dataset.freshness_basis is required when freshness is %q: a freshness claim must say how it was determined", d.Freshness)
		}
	}
	if d.Freshness == FreshnessStale {
		if strings.TrimSpace(d.StaleSince) == "" {
			add("dataset.stale_since is required when freshness is %q: the date the dataset was last current, so the staleness is structural, not only free text", FreshnessStale)
		}
	} else if strings.TrimSpace(d.StaleSince) != "" {
		add("dataset.stale_since is only meaningful with freshness %q, got freshness %q", FreshnessStale, d.Freshness)
	}
	if strings.TrimSpace(d.StaleSince) != "" {
		if _, err := time.Parse("2006-01-02", d.StaleSince); err != nil {
			add("dataset.stale_since must be a YYYY-MM-DD date, got %q", d.StaleSince)
		}
	}
	if d.Decontamination != nil {
		errs = append(errs, d.Decontamination.validate()...)
	}
	return errs
}

func (w DecontaminationWindow) validate() []error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	date := func(name, v string, must bool) time.Time {
		if strings.TrimSpace(v) == "" {
			if must {
				add("dataset.decontamination.%s is required", name)
			}
			return time.Time{}
		}
		t, err := time.Parse("2006-01-02", v)
		if err != nil {
			add("dataset.decontamination.%s must be a YYYY-MM-DD date, got %q", name, v)
		}
		return t
	}
	start := date("window_start", w.WindowStart, true)
	end := date("window_end", w.WindowEnd, false)
	if !start.IsZero() && !end.IsZero() && end.Before(start) {
		add("dataset.decontamination.window_end must not be before window_start")
	}
	if strings.TrimSpace(w.Check) == "" {
		add("dataset.decontamination.contamination_check is required when a window is documented: one of %v", contaminationCheckValues)
	} else if !slices.Contains(contaminationCheckValues, w.Check) {
		add("dataset.decontamination.contamination_check must be one of %v, got %q", contaminationCheckValues, w.Check)
	}
	if strings.TrimSpace(w.CheckedAt) != "" {
		date("checked_at", w.CheckedAt, false)
	}
	return errs
}

// DatasetAssessment is the report's view of the manifest's dataset block, with the
// run placed in the decontamination window and the comparability verdict computed. It
// is a pure function of the manifest, so a regenerated report is byte-identical.
type DatasetAssessment struct {
	DatasetProvenance
	// BenchmarkCodeVersion is the eval executor revision that produced the result. It is
	// always present; "unknown" means the build carried no VCS stamp.
	BenchmarkCodeVersion string `json:"benchmark_code_version"`
	// ResultStartedAt is when the run started, which places it in the window.
	ResultStartedAt string `json:"result_started_at,omitempty"`
	// OutsideWindow is nil when there is no window or no start time to place the run.
	OutsideWindow *bool `json:"outside_window,omitempty"`
	// DirectComparisonAllowed is false whenever any provenance reason is open; the
	// numbers are still reported, but a consumer must not compare them directly.
	DirectComparisonAllowed bool     `json:"direct_comparison_allowed"`
	NotComparableReasons    []string `json:"not_comparable_reasons,omitempty"`
}

// assessDataset places a result in its dataset's provenance. Every reason it returns
// is also a report warning, in report order: unversioned, freshness, contamination
// check, then the decontamination window. A legacy result (no dataset version) is
// labelled unversioned with freshness "unversioned" and never compared directly.
func assessDataset(d DatasetProvenance, legacy bool, startedAt, codeVersion string) DatasetAssessment {
	a := DatasetAssessment{DatasetProvenance: d, BenchmarkCodeVersion: codeVersion, ResultStartedAt: startedAt}
	bad := func(format string, args ...any) {
		a.NotComparableReasons = append(a.NotComparableReasons, fmt.Sprintf(format, args...))
	}
	if legacy || !d.Versioned() {
		// A legacy result: readable, its numbers preserved, but it names no dataset
		// version, so it is unversioned/unknown and excluded from direct comparison.
		a.Freshness = FreshnessUnversioned
		bad("dataset unrecorded: this result is unversioned/unknown and must not be compared directly with a versioned result (WS-N31, OQ-N31)")
		a.DirectComparisonAllowed = false
		return a
	}
	d = d.normalized()
	a.DatasetProvenance = d
	switch d.Freshness {
	case FreshnessCurrent:
	case FreshnessStale:
		bad("dataset %s is labelled stale since %s (%s): do not compare these numbers directly", d.label(), firstNonEmpty(d.StaleSince, "an unrecorded date"), d.FreshnessBasis)
	default:
		bad("dataset %s records no freshness: flagged as unknown rather than compared silently (OQ-N31)", d.label())
	}
	if w := d.Decontamination; w == nil {
		bad("dataset %s records no decontamination window: any comparison is unverified", d.label())
	} else {
		switch w.Check {
		case ContaminationPassed:
		case ContaminationFailed:
			bad("dataset %s: the contamination check failed: results are not comparable", d.label())
		case ContaminationNotRun:
			bad("dataset %s: the contamination check was not run: flagged, not compared silently", d.label())
		default:
			bad("dataset %s: contamination check status %q is unknown: flagged", d.label(), firstNonEmpty(w.Check, "unrecorded"))
		}
		if outside, why := outsideWindow(w, startedAt); outside == nil {
			bad("dataset %s: %s", d.label(), why)
		} else if *outside {
			a.OutsideWindow = outside
			bad("dataset %s: the result started %s, %s: flagged and excluded from direct comparison", d.label(), startedAt, why)
		} else {
			a.OutsideWindow = outside
		}
	}
	a.DirectComparisonAllowed = len(a.NotComparableReasons) == 0
	return a
}

// outsideWindow places a run's start in the window. A nil bool means it cannot be
// placed (no start time, or a malformed value) and why says so.
func outsideWindow(w *DecontaminationWindow, startedAt string) (*bool, string) {
	if strings.TrimSpace(startedAt) == "" {
		return nil, "the result start time is unrecorded, so it cannot be placed in the decontamination window"
	}
	day := strings.TrimSpace(startedAt)
	if len(day) > len("2006-01-02") {
		day = day[:len("2006-01-02")]
	}
	when, err := time.Parse("2006-01-02", day)
	if err != nil {
		return nil, fmt.Sprintf("the result start time %q is not a date, so it cannot be placed in the decontamination window", startedAt)
	}
	start, err := time.Parse("2006-01-02", w.WindowStart)
	if err != nil {
		return nil, "the decontamination window's start is not a date"
	}
	outside := when.Before(start)
	span := w.WindowStart
	if strings.TrimSpace(w.WindowEnd) != "" {
		span += ".." + w.WindowEnd
		if end, err := time.Parse("2006-01-02", w.WindowEnd); err == nil && when.After(end) {
			outside = true
		}
	} else {
		span += ".."
	}
	if outside {
		return &outside, fmt.Sprintf("outside the decontamination window %s", span)
	}
	return &outside, ""
}

// notComparableWarnings is the assessment's reasons as report warnings, in report
// order. An allowed comparison adds none: the dataset block states the verdict.
func (a DatasetAssessment) notComparableWarnings() []string {
	return slices.Clone(a.NotComparableReasons)
}

// benchmarkCodeVersion is the eval executor's own revision, recorded with every
// result. It is a package variable so tests can pin it, and the report reads the
// manifest's recorded value rather than calling this, keeping the report a pure
// function of eval.json and runs.jsonl.
var benchmarkCodeVersion = evalCodeVersion()

// evalCodeVersion derives the harness revision from the build's VCS stamp:
// "v1.2.3+abc123def456" for a tagged build, "abc123def456" for a local one, with
// "-dirty" when the tree had uncommitted changes at build time.
func evalCodeVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	var rev string
	dirty := false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	version := strings.TrimSpace(info.Main.Version)
	if version == "(devel)" {
		version = ""
	}
	if rev != "" {
		if len(rev) > 12 {
			rev = rev[:12]
		}
		if dirty {
			rev += "-dirty"
		}
		if version == "" {
			return rev
		}
		return version + "+" + rev
	}
	if version == "" {
		return "unknown"
	}
	return version
}
