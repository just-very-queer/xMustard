//go:build !windows

package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/openaifake"
)

// TestMain lets the test binary stand in for the command, so signals can be tested.
func TestMain(m *testing.M) {
	if os.Getenv("AGENT_TEST_MAIN") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

// A reader that goes away ends the run and the command it started; the command itself
// runs with the default SIGPIPE.
func TestClosedStdoutStopsTheRunningCommand(t *testing.T) {
	dir := t.TempDir()
	bash := func(cmd string) openaifake.Turn {
		return openaifake.Turn{Events: []openaifake.Event{{Text: "x"}, {ToolCall: &openaifake.ToolCall{ID: "1", Name: "bash",
			Arguments: `{"command":"` + cmd + `"}`}}, {Finish: "tool_calls"}}}
	}
	fake, err := openaifake.Start(openaifake.Script{openaifake.AnyModel: {
		bash("yes | head -1 > a; echo ${PIPESTATUS[0]} > status"), bash("sleep 1; touch b"), bash("touch c")}})
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	cmd := exec.Command(os.Args[0], "-p", "do it", "-workspace", dir)
	cmd.Env = append(os.Environ(), "AGENT_TEST_MAIN=1", "XMUSTARD_MODEL_BASE_URL="+fake.BaseURL(), "XMUSTARD_ORCHESTRATOR_MODEL=m",
		"XMUSTARD_API_BASE="+stubAPI(t), "XMUSTARD_WORKSPACE_ID=ws")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(out)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, "PIPESTATUS") {
			break
		}
	}
	out.Close()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the agent kept running without a reader")
	}
	if code := cmd.ProcessState.ExitCode(); code != exitFailed {
		t.Errorf("exit %d, want %d", code, exitFailed)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "status")); strings.TrimSpace(string(b)) != "141" {
		t.Errorf("yes ended with status %q, want 141 (SIGPIPE)", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "c")); err == nil {
		t.Error("the run went on without a reader")
	}
}
