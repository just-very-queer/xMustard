package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xmustard/api-go/internal/runverdict"
)

// Pipeline-run verdicts (WS-N26). Every run record carries one canonical verdict —
// clean, incomplete or failed — published as verdict_v2 beside the legacy status, and
// the report aggregates it. The verdict never replaces the status, never rewrites the
// exit code and never moves a run in or out of the evaluation denominator: a run is in
// the paired statistics exactly when its legacy status is completed, whatever its
// verdict. The only number the verdict governs is the clean-run headline, which counts
// clean runs alone.

// classifyRun returns rec's canonical verdict from what the record says about its
// execution. See runverdict.Classify for the order of the rules.
func classifyRun(rec *RunRecord) runverdict.V2 {
	return runverdict.Classify(verdictSignal(rec))
}

// verdictSignal is the classification input of one run record.
func verdictSignal(rec *RunRecord) runverdict.Signal {
	s := runverdict.Signal{UnreadableInputs: rec.UnreadableInputs}
	switch rec.Status {
	case StatusSkipped, StatusInterrupted:
		// The run never ran for a named reason: nothing was assessed.
		s.SkipReason = firstNonEmpty(rec.Reason, rec.Status)
		return s
	case StatusCompleted, StatusClientError, StatusError:
		// The harness started the run; a step may have failed, but it executed.
		s.Ran = true
	}
	if rec.Client != nil {
		s.ExitCode = &rec.Client.ExitCode
		s.TimedOut = rec.Client.TimedOut
	}
	// A step that failed without a usable process exit code: a harness error, an oracle
	// that did not run, or a client error event. An oracle that could not execute at all
	// (exited 126 or 127, or was killed at its timeout) assessed nothing: only a run whose
	// oracle executed and returned a genuine non-zero check result is a clean unresolved
	// run, so the exit is a failed step like an error.
	s.Failed = rec.Status == StatusError || rec.ClientError != "" ||
		(rec.Oracle != nil && (rec.Oracle.Error != "" || rec.Oracle.TimedOut || unrunnableOracle(rec.Oracle.ExitCode) != ""))
	// Positive evidence that the runner produced output: at least one transcript event
	// the harness could read, or a recorded diff. A zero count is never evidence that a
	// suite ran.
	s.ProducedOutput = producedOutput(rec)
	return s
}

// classifyRecord returns rec's canonical verdict and, unless the run is clean, its
// post-hoc infrastructure classification. A clean run gets none: it executed to
// completion with output and no failure, so ordinary text in its logs ("address
// already in use" before a retry, "collected 0 items", "timed out" in a message) is not
// an environment fault, and an advisory warning there would be wrong.
func classifyRecord(rec *RunRecord) runverdict.V2 {
	v := classifyRun(rec)
	if v.Verdict != runverdict.Clean {
		v.InfraFailure = classifyInfra(rec)
	}
	return v
}

// isUnreadableInput reports whether err is a failure to read or fetch a run's input.
func isUnreadableInput(err error) bool { return errors.Is(err, ErrUnreadableInput) }

// producedOutput reports whether the harness saw any output from the run's agent.
func producedOutput(rec *RunRecord) bool {
	if rec.Transcript != nil && (rec.Transcript.Events > 0 || rec.Transcript.UnparsedLines > 0 || rec.Transcript.FinalEvent) {
		return true
	}
	return rec.Churn != nil
}

// ensureVerdict returns rec's recorded verdict, or derives it for a record written by
// a build that did not classify runs. It never changes rec.
func ensureVerdict(rec *RunRecord) runverdict.V2 {
	if rec.VerdictV2 != nil && rec.VerdictV2.Verdict.Valid() {
		return *rec.VerdictV2
	}
	return classifyRun(rec)
}

// InfraFailures are post-hoc infrastructure classifications, kept apart by tier so an
// ambiguous fault is never aggregated into a confirmed environment one. They are
// advisory: every id here is still counted by its legacy status, so no denominator
// moves.
type InfraFailures struct {
	Environment []string `json:"environment,omitempty"`
	Ambiguous   []string `json:"ambiguous,omitempty"`
	// Reasons names each flagged run's signature, by pair id.
	Reasons map[string]string `json:"reasons,omitempty"`
}

// verdictWarnings state how the canonical verdict and the infrastructure classification
// qualify the numbers: a run that is not clean, and two failures at different tiers, are
// each said aloud.
func verdictWarnings(v *VerdictCounts, infra InfraFailures) []string {
	var out []string
	if v.Runs == 0 {
		return nil
	}
	if v.Clean != v.Runs {
		out = append(out, fmt.Sprintf("VERDICT: %d of %d run(s) are not clean (clean %d, incomplete %d, failed %d); only clean runs can be described as assessed", v.Runs-v.Clean, v.Runs, v.Clean, v.Incomplete, v.Failed))
	}
	if n := len(infra.Environment); n > 0 {
		out = append(out, fmt.Sprintf("INFRA: %d run(s) have a post-hoc environment failure (%s); they stay in the denominator exactly as recorded", n, strings.Join(infra.Environment, ", ")))
	}
	if n := len(infra.Ambiguous); n > 0 {
		out = append(out, fmt.Sprintf("INFRA: %d run(s) have a post-hoc ambiguous failure (%s); ambiguous is not an environment fault and is never aggregated as one", n, strings.Join(infra.Ambiguous, ", ")))
	}
	return out
}

// observe adds rec's infra classification, if it has one.
func (f *InfraFailures) observe(rec *RunRecord) {
	v := ensureVerdict(rec)
	if v.InfraFailure == nil {
		return
	}
	id := pairID(rec) + "/" + rec.Arm
	if v.InfraFailure.IsEnvironment() {
		f.Environment = append(f.Environment, id)
	} else {
		f.Ambiguous = append(f.Ambiguous, id)
	}
	if f.Reasons == nil {
		f.Reasons = map[string]string{}
	}
	f.Reasons[id] = v.InfraFailure.Reason
}

// infraScanBytes bounds how much of one log the post-hoc scan reads: the end, where a
// runner reports an out-of-memory kill or a missing tool.
const infraScanBytes = 64 << 10

// classifyInfra reads the run's already-written logs (its client stderr, then its
// oracle and verify logs) and returns the first infrastructure signature in them, or
// nil. It is post-hoc and read-only: it runs nothing, takes no decision about whether
// the run is evaluated, and leaves the run's status, exit code and denominator exactly
// as recorded.
func classifyInfra(rec *RunRecord) *runverdict.InfraFailure {
	if rec.Artifacts == "" {
		return nil
	}
	for _, name := range []string{"client.stderr.log", "oracle.log", "verify.log"} {
		path := filepath.Join(rec.outDir, filepath.FromSlash(rec.Artifacts), name)
		text, err := tailFile(path, infraScanBytes)
		if err != nil || strings.TrimSpace(text) == "" {
			continue
		}
		if f := runverdict.ClassifyText(text); f != nil {
			return f
		}
	}
	return nil
}

// tailFile reads at most maxBytes from the end of path.
func tailFile(path string, maxBytes int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	size := info.Size()
	n := min(size, maxBytes)
	buf := make([]byte, n)
	m, err := f.ReadAt(buf, size-n)
	if err != nil && m == 0 {
		return "", err
	}
	return string(buf[:m]), nil
}
