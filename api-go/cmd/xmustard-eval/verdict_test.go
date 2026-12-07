package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xmustard/api-go/internal/runverdict"
)

// verdictRecord is a completed run record with a transcript and an oracle, as the
// harness writes one; cases vary the parts a verdict reads.
func verdictRecord(task string) RunRecord {
	return RunRecord{Schema: RunSchema, TaskID: task, TaskClass: "bugfix", Arm: ArmBaseline, Status: StatusCompleted,
		Client:     &ClientExit{ExitCode: 0, WallMS: 10},
		Transcript: &Transcript{Events: 3, FinalEvent: true, UsageReported: true},
		Oracle:     &CheckResult{ExitCode: 1}}
}

// ptrVerdict returns a pointer to v, for a record field.
func ptrVerdict(v runverdict.V2) *runverdict.V2 { return &v }

// A no-output runner is failed; an unreadable input is incomplete; a completed run with
// a clean execution is clean. Each is the acceptance point stated on the record.
func TestClassifyRunVerdict(t *testing.T) {
	cases := []struct {
		name string
		rec  RunRecord
		want runverdict.Verdict
	}{
		{"a no-output runner is failed, not clean",
			RunRecord{Schema: RunSchema, TaskID: "t", Arm: ArmBaseline, Status: StatusCompleted,
				Client: &ClientExit{ExitCode: 0}, Oracle: &CheckResult{ExitCode: 0}}, runverdict.Failed},
		{"an unreadable input is incomplete",
			func() RunRecord {
				r := verdictRecord("t")
				r.UnreadableInputs = []string{"corpus.yaml: permission denied"}
				return r
			}(), runverdict.Incomplete},
		{"a skipped run is incomplete",
			RunRecord{Schema: RunSchema, TaskID: "t", Arm: ArmBaseline, Status: StatusSkipped, Reason: "placeholder: no hooks"}, runverdict.Incomplete},
		{"an interrupted run is incomplete",
			RunRecord{Schema: RunSchema, TaskID: "t", Arm: ArmBaseline, Status: StatusInterrupted, Reason: "interrupted during the agent run"}, runverdict.Incomplete},
		{"a clean run that resolved nothing is still clean",
			verdictRecord("t"), runverdict.Clean},
		{"a timed-out client is failed",
			func() RunRecord { r := verdictRecord("t"); r.Client.TimedOut = true; return r }(), runverdict.Failed},
		{"a non-zero client exit is failed",
			func() RunRecord { r := verdictRecord("t"); r.Client.ExitCode = 3; return r }(), runverdict.Failed},
		{"a harness error without a client is failed",
			RunRecord{Schema: RunSchema, TaskID: "t", Arm: ArmBaseline, Status: StatusError, Reason: "create worktree: denied"}, runverdict.Failed},
		// An oracle that never ran its check assessed nothing: only an oracle that
		// executed and returned a genuine non-zero result is a clean unresolved run.
		{"an oracle that exited 127 is failed",
			func() RunRecord { r := verdictRecord("t"); r.Oracle.ExitCode = 127; return r }(), runverdict.Failed},
		{"an oracle that exited 126 is failed",
			func() RunRecord { r := verdictRecord("t"); r.Oracle.ExitCode = 126; return r }(), runverdict.Failed},
		{"a timed-out oracle is failed",
			func() RunRecord { r := verdictRecord("t"); r.Oracle.TimedOut = true; return r }(), runverdict.Failed},
	}
	for _, c := range cases {
		if got := classifyRun(&c.rec).Verdict; got != c.want {
			t.Errorf("%s: verdict %q, want %q (%+v)", c.name, got, c.want, c.rec)
		}
	}
}

// Only a clean run contributes to the success headline, and a verdict never moves a run
// in or out of the denominator.
func TestOnlyCleanContributesTheHeadlineAndNotTheDenominator(t *testing.T) {
	m := syntheticManifest()
	one := verdictRecord("t1") // Resolved
	one.Resolved = true
	// A "resolved" run that produced no output: its resolve must not lift the headline.
	noOutput := RunRecord{Schema: RunSchema, TaskID: "t2", TaskClass: "bugfix", Arm: ArmBaseline, Status: StatusCompleted,
		Resolved: true, Client: &ClientExit{ExitCode: 0}, Oracle: &CheckResult{ExitCode: 0}}
	// A skipped run: incomplete, and not completed, so not in the denominator.
	skipped := RunRecord{Schema: RunSchema, TaskID: "t3", Arm: ArmBaseline, Status: StatusSkipped, Reason: "placeholder: no hooks"}
	rep := buildReport(m, []RunRecord{one, noOutput, skipped})

	base := -1
	for i, a := range rep.ArmSummaries {
		if a.Arm == ArmBaseline {
			base = i
		}
	}
	if base < 0 {
		t.Fatal("no baseline summary")
	}
	a := rep.ArmSummaries[base]
	if a.Completed != 2 || a.Resolved != 2 {
		t.Fatalf("the legacy numbers must not move: completed %d resolved %d", a.Completed, a.Resolved)
	}
	if a.Clean != 1 || a.CleanResolved != 1 || a.NotClean != 1 || a.HeadlineRate != 1 {
		t.Fatalf("headline must count clean runs only: %+v", a)
	}
	if a.Denominator != 2 {
		t.Fatalf("the denominator is every completed run (2), not the clean ones: %d", a.Denominator)
	}
	if rep.Verdicts.DenominatorCounted != 2 || rep.Verdicts.Clean != 1 || rep.Verdicts.Incomplete != 1 || rep.Verdicts.Failed != 1 {
		t.Fatalf("verdict counts = %+v", rep.Verdicts)
	}
	if len(rep.NotCompleted) != 1 || rep.NotCompleted[0].Verdict != string(runverdict.Incomplete) {
		t.Fatalf("not_completed must name the verdict: %+v", rep.NotCompleted)
	}
}

// The post-hoc infra classification is read from the run's logs, keeps tiers apart, and
// changes no count or denominator.
func TestInfraFailureNeverChangesTheDenominator(t *testing.T) {
	dir := t.TempDir()
	art := filepath.Join("runs", "t", "baseline", "r0")
	if err := os.MkdirAll(filepath.Join(dir, art), 0o755); err != nil {
		t.Fatal(err)
	}
	env := verdictRecord("t1")
	env.Arm, env.outDir, env.Artifacts = ArmBaseline, dir, filepath.ToSlash(filepath.Join("runs", "t1", "baseline", "r0"))
	env.Client.ExitCode = 1 // a non-clean run is where the scan applies
	amb := verdictRecord("t2")
	amb.Arm, amb.outDir, amb.Artifacts = ArmBaseline, dir, filepath.ToSlash(filepath.Join("runs", "t2", "baseline", "r0"))
	amb.Client.ExitCode = 1
	writeLog := func(rec *RunRecord, body string) {
		t.Helper()
		dir := filepath.Join(rec.outDir, filepath.FromSlash(rec.Artifacts))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "client.stderr.log"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeLog(&env, "Killed\n")
	writeLog(&amb, "Error: Cannot find module 'x'\n")
	// The verdict is written with the record, as the executor writes it.
	for _, rec := range []*RunRecord{&env, &amb} {
		v := classifyRecord(rec)
		rec.VerdictV2 = &v
	}
	// A clean run is never given a post-hoc fault, whatever its logs say.
	clean := verdictRecord("t3")
	clean.Arm, clean.outDir, clean.Artifacts = ArmBaseline, dir, filepath.ToSlash(filepath.Join("runs", "t3", "baseline", "r0"))
	writeLog(&clean, "error: address already in use, retrying\ncollected 0 items (nothing to run)\n")
	clean.VerdictV2 = ptrVerdict(classifyRecord(&clean))
	if clean.VerdictV2.Verdict != runverdict.Clean || clean.VerdictV2.InfraFailure != nil {
		t.Fatalf("a clean run got an infra fault: %+v", clean.VerdictV2)
	}
	m := syntheticManifest()
	rep := buildReport(m, []RunRecord{env, amb})
	if want := env.TaskID + "#r0/" + ArmBaseline; len(rep.InfraFailures.Environment) != 1 || rep.InfraFailures.Environment[0] != want {
		t.Fatalf("environment faults = %v, want %s", rep.InfraFailures.Environment, want)
	}
	if want := amb.TaskID + "#r0/" + ArmBaseline; len(rep.InfraFailures.Ambiguous) != 1 || rep.InfraFailures.Ambiguous[0] != want {
		t.Fatalf("ambiguous faults = %v, want %s", rep.InfraFailures.Ambiguous, want)
	}
	// An ambiguous fault must never be aggregated as environment.
	if strings.Contains(strings.Join(rep.InfraFailures.Environment, ","), amb.TaskID) {
		t.Fatal("an ambiguous fault was aggregated into environment")
	}
	if rep.Verdicts.DenominatorCounted != 2 || rep.Counts[StatusCompleted] != 2 {
		t.Fatalf("the classification moved the denominator: verdicts %+v counts %v", rep.Verdicts, rep.Counts)
	}
	if rep.ArmSummaries[0].Denominator != 2 {
		t.Fatalf("arm denominator changed: %+v", rep.ArmSummaries[0])
	}
}

// A record written before the field existed carries no verdict; the report derives it
// rather than leaving the run unclassified, and the derived value is JSON-persisted.
func TestRecordedVerdictRoundTripsAndDerivesForLegacy(t *testing.T) {
	rec := verdictRecord("t")
	v := classifyRun(&rec)
	rec.VerdictV2 = &v
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"verdict_v2":{"schema":"xmustard.verdict/v2","verdict":"clean"}`) {
		t.Fatalf("record verdict shape: %s", b)
	}
	var back RunRecord
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if got := ensureVerdict(&back); got.Verdict != runverdict.Clean {
		t.Fatalf("round trip verdict = %+v", got)
	}
	// A legacy record with no verdict derives one and is never read clean silently.
	legacy := verdictRecord("t")
	legacy.VerdictV2 = nil
	if got := ensureVerdict(&legacy); got.Verdict != runverdict.Clean {
		t.Fatalf("legacy record derived %q, want clean", got.Verdict)
	}
	// The unreadable-input classification uses the sentinel the repo prep wraps.
	if !isUnreadableInput(ErrUnreadableInput) {
		t.Fatal("the unreadable-input sentinel must be recognised")
	}
}

// An unreadable fixture is an unreadable input: the verdict is incomplete, not failed.
func TestAnUnreadableFixtureIsIncomplete(t *testing.T) {
	c := &Corpus{Name: "c", Path: filepath.Join(t.TempDir(), "corpus.yaml"), Dir: t.TempDir()}
	task := &Task{ID: "t", Class: "bugfix", Prompt: "p"}
	task.Repo.Fixture = "fixtures/missing"
	repo, sha, err := prepareRepo(c, task, t.TempDir())
	if err == nil {
		t.Fatalf("a missing fixture prepared %s %s", repo, sha)
	}
	if !isUnreadableInput(err) {
		t.Fatalf("a missing fixture is an unreadable input, got %v", err)
	}
	rec := RunRecord{Schema: RunSchema, TaskID: task.ID, Arm: ArmBaseline, Status: StatusError, Reason: err.Error()}
	if isUnreadableInput(err) {
		rec.UnreadableInputs = []string{err.Error()}
	}
	if got := classifyRun(&rec).Verdict; got != runverdict.Incomplete {
		t.Fatalf("unreadable fixture verdict = %q", got)
	}
}

// The Execute path records an unreadable input end to end: a corpus whose fixture
// disappeared after it was loaded writes runs.jsonl with unreadable_inputs set and the
// run incomplete, not failed for a harness error.
func TestExecuteRecordsAnUnreadableInputAsIncomplete(t *testing.T) {
	path := writeFixtureCorpus(t, nil)
	c := loadTestCorpus(t, path)
	// The corpus is loaded; the fixture it names is gone when the run prepares its repo.
	if err := os.RemoveAll(filepath.Join(c.Dir, "fixtures", "app")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	cfg := prepared(t, &RunConfig{Driver: "fake:claude", Arms: []string{ArmBaselineNoMCP}, Tasks: []string{"flip"}}, c, out)
	if _, err := Execute(context.Background(), cfg, c); err != nil {
		t.Fatal(err)
	}
	recs := readRecords(t, out)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	r := recs[0]
	if r.Status != StatusError || len(r.UnreadableInputs) != 1 || r.VerdictV2 == nil || r.VerdictV2.Verdict != runverdict.Incomplete {
		t.Fatalf("an unreadable fixture must record an incomplete run: %+v", r)
	}
}
