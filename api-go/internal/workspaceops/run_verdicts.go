package workspaceops

import (
	"strings"

	"xmustard/api-go/internal/govstore"
	"xmustard/api-go/internal/runverdict"
)

// Run verdicts on recorded outcomes (WS-N26). A run outcome already records a legacy
// status (passed, failed, timed_out) and the process exit code. Beside them it now
// stores the canonical, versioned verdict — clean, incomplete or failed — and an
// optional post-hoc infrastructure classification. The verdict is derived from the
// same facts the status comes from; it never rewrites the status, the exit code or any
// count. A row written before the column existed reads back with an empty verdict, and
// outcomeVerdict derives it then, so a stored NULL is never read as clean.

// platformRunVerdict classifies a platform run with the same rules: a queued, planning,
// running, cancelled or interrupted run assessed nothing (incomplete), a completed run
// with an output file and a zero exit is clean, and a failed or errored run is failed.
func platformRunVerdict(run *runRecord) runverdict.V2 {
	s := runverdict.Signal{ExitCode: run.ExitCode}
	switch strings.ToLower(strings.TrimSpace(run.Status)) {
	case "completed", "succeeded", "success", "done":
		s.Ran = true
		s.Failed = run.Error != nil && strings.TrimSpace(*run.Error) != ""
		s.ProducedOutput = strings.TrimSpace(run.OutputPath) != ""
	case "failed", "error", "errored":
		s.Ran = true
		// A recorded failure status is the failure itself, whatever the exit code or
		// output says; Classify's own failure tests then order the reason.
		s.Failed = true
		s.ProducedOutput = strings.TrimSpace(run.OutputPath) != "" || run.ExitCode != nil
	case "cancelled", "canceled", "interrupted":
		s.SkipReason = "run " + run.Status
	case "queued", "planning", "running":
		s.SkipReason = "run " + run.Status
	default:
		s.SkipReason = "run status " + run.Status
	}
	return runverdict.Classify(s)
}

// outcomeVerdict returns rec's canonical verdict: the stored one when the row has it,
// otherwise derived from the stored facts.
func outcomeVerdict(rec govstore.RunOutcome) runverdict.V2 {
	if rec.VerdictV2 != "" {
		v := runverdict.V2{Schema: runverdict.Schema, Verdict: runverdict.Verdict(rec.VerdictV2)}
		if rec.InfraTier != "" {
			v.InfraFailure = &runverdict.InfraFailure{Reason: rec.InfraReason, Tier: rec.InfraTier}
		}
		return v
	}
	return runverdict.Classify(verdictSignalFor(rec))
}

// verdictSignalFor is the classification input of a stored outcome.
func verdictSignalFor(rec govstore.RunOutcome) runverdict.Signal {
	// An outcome row exists because some output was read, pasted or captured, which is
	// the positive evidence that a runner produced output.
	return runverdict.Signal{
		Ran:            rec.Status != "",
		TimedOut:       rec.Status == govstore.RunTimedOut,
		ExitCode:       rec.ExitCode,
		Failed:         rec.Failed,
		ProducedOutput: rec.OutputBytes > 0 || rec.Tail != "",
	}
}

// classifiedOutcome stamps out.in with the verdict and the optional infra
// classification derived from its analyzed output. It runs after the status and the
// analysis are set, and it reads them only.
func classifiedOutcome(out *collectedOutput) {
	v := runverdict.Classify(runverdict.Signal{
		Ran:            true,
		TimedOut:       out.analysis.TimedOut || out.in.Status == govstore.RunTimedOut,
		ExitCode:       out.in.ExitCode,
		Failed:         out.in.Status == govstore.RunFailed,
		ProducedOutput: out.in.OutputBytes > 0 || out.in.Tail != "",
	})
	out.in.VerdictV2 = string(v.Verdict)
	// The post-hoc classification reads the analyzed text the outcome already holds.
	if f := runverdict.ClassifyText(out.in.Tail); f != nil {
		out.in.InfraReason, out.in.InfraTier = f.Reason, f.Tier
	}
}
