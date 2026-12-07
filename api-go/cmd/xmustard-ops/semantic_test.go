package main

import (
	"os"
	"strings"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// The semantic lane's operator surface (WS-N34): status reads, enable prints the notice
// and records the version, disable clears it, and no path enables the lane by itself.
func TestSemanticCommandPrintsAndRecordsTheNotice(t *testing.T) {
	dir := t.TempDir()
	e, out, errOut := testEnv(nil, "")
	if code := runSemantic(e, []string{"status", "--data-dir", dir}); code != 0 {
		t.Fatalf("status: %d %s", code, errOut)
	}
	if shown := decodeOut(t, out); shown["enabled"] != false || shown["held"] != "disabled" {
		t.Fatalf("a fresh store must be disabled: %v", shown)
	}

	// enable without --yes and no terminal is refused, and changes nothing
	out.Reset()
	errOut.Reset()
	if code := runSemantic(e, []string{"enable", "--data-dir", dir}); code != exitError {
		t.Fatalf("enable without a terminal must refuse: %d", code)
	}
	if !strings.Contains(errOut.String(), "semantic intent lane sends") {
		t.Fatalf("enable must print the egress notice, got %q", errOut)
	}
	if workspaceops.ReadSemanticNotice(dir) != nil {
		t.Fatal("a refused enable must record nothing")
	}

	// --yes records the current version and still does not enable the lane
	out.Reset()
	errOut.Reset()
	if code := runSemantic(e, []string{"enable", "--data-dir", dir, "--yes"}); code != 0 {
		t.Fatalf("enable --yes: %d %s", code, errOut)
	}
	record := workspaceops.ReadSemanticNotice(dir)
	if record == nil || record.Version != workspaceops.SemanticNoticeVersion {
		t.Fatalf("record: %+v", record)
	}

	// status now reports the acknowledgement, and stays held because the switch is off
	out.Reset()
	if code := runSemantic(e, []string{"status", "--data-dir", dir}); code != 0 {
		t.Fatalf("status: %d", code)
	}
	if shown := decodeOut(t, out); shown["notice_acknowledged"] != true || shown["enabled"] != false {
		t.Fatalf("status after enable: %v", shown)
	}

	// disable clears it
	out.Reset()
	if code := runSemantic(e, []string{"disable", "--data-dir", dir}); code != 0 {
		t.Fatalf("disable: %d", code)
	}
	if workspaceops.ReadSemanticNotice(dir) != nil {
		t.Fatal("disable must clear the record")
	}
}

// An inherited switch and fixture still cannot enable the lane through the command: the
// command records the notice, not the switch, and the switch is operator environment.
func TestSemanticEnableNeverSetsTheSwitch(t *testing.T) {
	dir := t.TempDir()
	e, _, _ := testEnv(nil, "")
	if code := runSemantic(e, []string{"enable", "--data-dir", dir, "--yes"}); code != 0 {
		t.Fatalf("enable: %d", code)
	}
	if os.Getenv(workspaceops.SemanticEnabledEnv) != "" {
		t.Fatal("enable must not set the process switch")
	}
	if _, err := os.Stat(workspaceops.SemanticFixtureEnv); err == nil {
		t.Fatal("enable must not create a fixture")
	}
}
