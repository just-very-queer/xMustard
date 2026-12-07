package runverdict

import (
	"encoding/json"
	"strings"
	"testing"
)

func intPtr(n int) *int { return &n }

// The four acceptance points, each as a case of one table: a no-output runner is
// failed, an unreadable input is incomplete, a clean run is the only one that can be
// clean, and a skip is incomplete rather than failed.
func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		in   Signal
		want Verdict
	}{
		{"a runner that produced no output is failed, not clean",
			Signal{Ran: false}, Failed},
		{"a silent runner is failed even when it exited 0",
			Signal{Ran: true, ExitCode: intPtr(0), ProducedOutput: false}, Failed},
		{"a run with no exit status recorded is failed",
			Signal{Ran: true, ExitCode: nil, ProducedOutput: true}, Failed},
		{"an unreadable input is incomplete",
			Signal{Ran: true, ExitCode: intPtr(0), ProducedOutput: true, UnreadableInputs: []string{"corpus.yaml"}}, Incomplete},
		{"an unreadable input is incomplete even when the run failed elsewhere",
			Signal{Ran: true, ExitCode: intPtr(2), ProducedOutput: true, UnreadableInputs: []string{"oracle"}}, Incomplete},
		{"an unreadable input outranks a silent runner",
			Signal{Ran: false, UnreadableInputs: []string{"corpus.yaml"}}, Incomplete},
		{"a skipped run is incomplete",
			Signal{Ran: false, SkipReason: "placeholder: no hooks"}, Incomplete},
		{"a timed-out run is failed",
			Signal{Ran: true, TimedOut: true, ExitCode: intPtr(-1), ProducedOutput: true}, Failed},
		{"a non-zero exit is failed",
			Signal{Ran: true, ExitCode: intPtr(1), ProducedOutput: true}, Failed},
		{"a step that errored without an exit code is failed",
			Signal{Ran: true, Failed: true, ProducedOutput: true}, Failed},
		{"a zero exit with output is clean",
			Signal{Ran: true, ExitCode: intPtr(0), ProducedOutput: true}, Clean},
	}
	for _, c := range cases {
		v := Classify(c.in)
		if v.Verdict != c.want {
			t.Errorf("%s: verdict %q, want %q (%+v)", c.name, v.Verdict, c.want, v)
		}
		if v.Schema != Schema || !v.Verdict.Valid() {
			t.Errorf("%s: schema %q, verdict %q", c.name, v.Schema, v.Verdict)
		}
	}
}

// A clean verdict is the only one that can be clean, and an unresolved but clean run
// is still clean: the verdict classifies the run, not the task's outcome.
func TestCleanIsNotUnresolved(t *testing.T) {
	zero := 0
	if v := Classify(Signal{Ran: true, ExitCode: &zero, ProducedOutput: true}); v.Verdict != Clean {
		t.Fatalf("a run whose oracle failed is still a clean run: %+v", v)
	}
}

// The published object is JSON-shaped and versioned, and its infra_failure is omitted
// when there is none.
func TestV2JSON(t *testing.T) {
	v := Classify(Signal{Ran: true, ExitCode: intPtr(0), ProducedOutput: true})
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "infra_failure") {
		t.Fatalf("no infra failure must not be published: %s", b)
	}
	var back V2
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Schema != Schema || back.Verdict != Clean {
		t.Fatalf("round trip = %+v", back)
	}
	with := v
	with.InfraFailure = &InfraFailure{Reason: "out_of_memory", Tier: TierEnvironment}
	b, _ = json.Marshal(with)
	if !strings.Contains(string(b), `"infra_failure":{"reason":"out_of_memory","tier":"environment"}`) {
		t.Fatalf("infra failure shape: %s", b)
	}
}

// An ambiguous infrastructure fault is not an environment one.
func TestAmbiguousIsNeverEnvironment(t *testing.T) {
	if (&InfraFailure{Tier: TierAmbiguous}).IsEnvironment() {
		t.Fatal("ambiguous must never report as environment")
	}
	if (&InfraFailure{Tier: TierEnvironment}).IsEnvironment() != true {
		t.Fatal("environment must report as environment")
	}
	var nilF *InfraFailure
	if nilF.IsEnvironment() {
		t.Fatal("a nil fault is not environment")
	}
	if got := ClassifyText("Error: Cannot find module 'lodash'"); got == nil || got.Tier != TierAmbiguous || got.Reason != "missing_module" {
		t.Fatalf("a missing module is ambiguous, not environment: %+v", got)
	}
	if got := ClassifyText("Killed"); got == nil || got.Tier != TierEnvironment || got.Reason != "out_of_memory" {
		t.Fatalf("an OOM kill is environment: %+v", got)
	}
	if got := ClassifyText("--- FAIL: TestFoo (0.00s)\n    want 3, got 4"); got != nil {
		t.Fatalf("a genuine test failure is not an infra fault: %+v", got)
	}
	if got := ClassifyText("   \n\t"); got != nil {
		t.Fatalf("empty text classifies nothing: %+v", got)
	}
	// first hit wins, in table order: an OOM line before a module line is environment
	if got := ClassifyText("out of memory\nCannot find module 'x'"); got == nil || got.Tier != TierEnvironment {
		t.Fatalf("first signature wins: %+v", got)
	}
}
