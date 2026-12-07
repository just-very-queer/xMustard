// Package runverdict holds the canonical pipeline-run verdict (WS-N26).
//
// Every pipeline run has exactly one verdict: clean (it ran to completion and every
// input was assessed), incomplete (some input was not assessed) or failed (the
// execution produced a failure or no valid output). The verdict is published beside
// the legacy status as the versioned `verdict_v2` field, and it never replaces it:
// the recorded exit code stays the exit code, and a run's place in an evaluation
// denominator is decided by the legacy record, not by this classification.
//
// Infrastructure failures are a separate, optional, post-hoc classification
// (`infra_failure{reason,tier}`). A run flagged at tier `environment` is reported
// apart from one at tier `ambiguous`, so an ambiguous fault is never counted as a
// confirmed environment one. Neither tier changes a verdict, an exit code or a
// denominator: the classification is read-only, and the design draws on SWE-bench's
// post-hoc infrastructure classification (MIT; cited as a design reference, no code
// copied).
package runverdict

import (
	"fmt"
	"regexp"
	"strings"
)

// Verdict is the canonical classification of one pipeline run.
type Verdict string

const (
	// Clean: the run executed to completion and every input was assessed. A clean run
	// is not necessarily a successful task run: the oracle may have found the task
	// unresolved, and the run still stands as a clean assessment.
	Clean Verdict = "clean"
	// Incomplete: some input was not assessed (skipped, never run, interrupted, or an
	// unreadable input), so neither clean nor failed can be asserted.
	Incomplete Verdict = "incomplete"
	// Failed: the execution produced a failure or no valid output.
	Failed Verdict = "failed"
)

// Schema versions the published verdict object. The field that carries it is named
// verdict_v2, so a client reads the version from the field name and from this member.
const Schema = "xmustard.verdict/v2"

// Infrastructure-failure tiers. An environment fault cannot plausibly be caused by
// the change under test; an ambiguous one can come either from the environment or
// from the change, so it is reported separately and never aggregated as environment.
const (
	TierEnvironment = "environment"
	TierAmbiguous   = "ambiguous"
)

// InfraFailure is a post-hoc infrastructure classification of one run.
type InfraFailure struct {
	Reason string `json:"reason"`
	Tier   string `json:"tier"`
}

// IsEnvironment reports whether f is a confirmed environment fault. Ambiguous is
// never environment: callers that aggregate faults must use this, not a non-empty
// tier.
func (f *InfraFailure) IsEnvironment() bool { return f != nil && f.Tier == TierEnvironment }

// Signal is what a run's recorded result says about its execution. It carries the
// facts classification needs and nothing that classification is allowed to change.
type Signal struct {
	// Ran is true when the run's process(es) executed and produced a result. A run that
	// never ran, or produced no result at all, is failed unless SkipReason says an input
	// was never assessed.
	Ran bool
	// SkipReason names why a run that did not run was not run (skipped, interrupted).
	// It makes the verdict incomplete: the input was not assessed.
	SkipReason string
	// TimedOut is true when a step of the run was killed at its timeout.
	TimedOut bool
	// ExitCode is the recorded process exit code, or nil when the record has none. It
	// stays on the record unchanged.
	ExitCode *int
	// Failed is true when the record's own result says a step failed without a usable
	// exit code: a harness step that errored, an oracle that did not run, a test result
	// that failed.
	Failed bool
	// ProducedOutput is true when the run's output held at least one record the harness
	// could read. A run with no output and no exit status has no positive evidence that
	// it executed.
	ProducedOutput bool
	// UnreadableInputs names the inputs the run was meant to assess but could not read.
	// Any one of them makes the verdict incomplete.
	UnreadableInputs []string
}

// V2 is the versioned verdict published beside a legacy status, exit code and
// denominator.
type V2 struct {
	Schema       string        `json:"schema"`
	Verdict      Verdict       `json:"verdict"`
	Reason       string        `json:"reason,omitempty"`
	InfraFailure *InfraFailure `json:"infra_failure,omitempty"`
}

// Valid reports whether v is one of the three canonical verdicts.
func (v Verdict) Valid() bool { return v == Clean || v == Incomplete || v == Failed }

// Classify returns the canonical verdict of one run. Its order is deliberate and
// documented because each step is an acceptance point:
//
//  1. an unreadable input means some input was not assessed: incomplete, whatever else
//     the record says, because no failure can be attributed to a run that could not
//     read what it was asked to judge;
//  2. a run that never ran for a named reason (skipped, interrupted) assessed nothing:
//     incomplete;
//  3. a run that never ran, for no reason given, produced no result: failed;
//  4. a run that produced no output at all is failed, even if its process exited 0: a
//     silent runner is not positive evidence that anything was executed or assessed
//     ("a zero count read as evidence turns a suite that never ran into a resolved
//     instance");
//  5. a timeout or a non-zero exit is a failure of execution;
//  6. a record whose own result says a step failed is failed;
//  7. a run with no exit status at all has no valid output: failed;
//  8. otherwise the run executed and every input was assessed: clean.
func Classify(s Signal) V2 {
	v := V2{Schema: Schema}
	switch {
	case len(s.UnreadableInputs) > 0:
		v.Verdict, v.Reason = Incomplete, "inputs not assessed: "+strings.Join(s.UnreadableInputs, ", ")
	case !s.Ran && s.SkipReason != "":
		v.Verdict, v.Reason = Incomplete, "not run: "+s.SkipReason
	case !s.Ran:
		v.Verdict, v.Reason = Failed, "no result: the runner produced nothing"
	case !s.ProducedOutput:
		v.Verdict, v.Reason = Failed, "no output: the runner produced nothing to assess"
	case s.TimedOut:
		v.Verdict, v.Reason = Failed, "timed out"
	case s.ExitCode != nil && *s.ExitCode != 0:
		v.Verdict, v.Reason = Failed, fmt.Sprintf("exited %d", *s.ExitCode)
	case s.Failed:
		v.Verdict, v.Reason = Failed, "an execution step failed"
	case s.ExitCode == nil:
		v.Verdict, v.Reason = Failed, "no valid output: no exit status recorded"
	default:
		v.Verdict = Clean
	}
	return v
}

// infraSignatures are the post-hoc infrastructure signatures, matched in order; the
// first hit wins. Environment entries cannot plausibly be caused by the change under
// test; ambiguous entries can, so they are never reported as confirmed environment
// faults. The table is evidence from logs the harness already keeps, never a decision
// about whether a run is evaluated.
var infraSignatures = []struct {
	reason, tier string
	re           *regexp.Regexp
}{
	{"out_of_memory", TierEnvironment, regexp.MustCompile(`(?m)Cannot allocate memory|OutOfMemoryError|out of memory|^Killed$`)},
	{"disk_full", TierEnvironment, regexp.MustCompile(`No space left on device`)},
	{"port_in_use", TierEnvironment, regexp.MustCompile(`address already in use`)},
	{"container_unavailable", TierEnvironment, regexp.MustCompile(`Cannot connect to the Docker daemon|Error response from daemon`)},
	{"sandbox_unavailable", TierEnvironment, regexp.MustCompile(`sandbox_apply: Operation not permitted|bwrap: |sandbox-exec: `)},
	{"network_unreachable", TierEnvironment, regexp.MustCompile(`Could not resolve host|Temporary failure in name resolution`)},
	{"missing_module", TierAmbiguous, regexp.MustCompile(`Cannot find module|MODULE_NOT_FOUND|ModuleNotFoundError`)},
	{"no_tests_collected", TierAmbiguous, regexp.MustCompile(`no tests ran|collected 0 items`)},
	{"timeout", TierAmbiguous, regexp.MustCompile(`(?i)timed out|timeout error`)},
}

// ClassifyText returns the first infrastructure signature in text, or nil when the
// text shows none. It only reads: it runs nothing and marks nothing as evaluated.
func ClassifyText(text string) *InfraFailure {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	for _, s := range infraSignatures {
		if s.re.MatchString(text) {
			return &InfraFailure{Reason: s.reason, Tier: s.tier}
		}
	}
	return nil
}
