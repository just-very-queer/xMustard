//go:build !windows

package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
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

// The real signals of interactive mode: the first interrupt stops the turn's command and
// the session goes on; a second one, while the first is still at work, leaves at once.
func TestInterruptSignals(t *testing.T) {
	bash := openaifake.Turn{Events: []openaifake.Event{{ToolCall: &openaifake.ToolCall{ID: "1", Name: "bash",
		Arguments: `{"command":"trap '' TERM; touch started; for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30; do sleep 0.1; done"}`}}, {Finish: "tool_calls"}}}
	for name, twice := range map[string]bool{"once": false, "twice": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fake, err := openaifake.Start(openaifake.Script{openaifake.AnyModel: {bash, say("ok")}})
			if err != nil {
				t.Fatal(err)
			}
			defer fake.Close()
			cmd := exec.Command(os.Args[0], "-workspace", dir)
			cmd.Env = append(os.Environ(), "AGENT_TEST_MAIN=1", "XMUSTARD_MODEL_BASE_URL="+fake.BaseURL(), "XMUSTARD_ORCHESTRATOR_MODEL=m",
				"XMUSTARD_API_BASE="+stubAPI(t), "XMUSTARD_WORKSPACE_ID=ws")
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			cmd.Stdout = &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
			_, _ = in.Write([]byte("first\n"))
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the command did not start")
				}
			}
			_ = cmd.Process.Signal(syscall.SIGINT)
			want := 0
			began := time.Now()
			if twice {
				time.Sleep(300 * time.Millisecond) // two at once would arrive as one
				_ = cmd.Process.Signal(syscall.SIGINT)
				want = exitCancelled
			} else {
				_, _ = in.Write([]byte("second\n"))
				_ = in.Close()
			}
			_ = cmd.Wait()
			if code := cmd.ProcessState.ExitCode(); code != want {
				t.Fatalf("exit %d, want %d\n%s", code, want, out.String())
			}
			if twice && time.Since(began) > 2*time.Second {
				t.Errorf("leaving took %s", time.Since(began))
			}
			if n := len(fake.Requests()); !twice && n != 2 {
				t.Errorf("%d requests\n%s", n, out.String())
			}
		})
	}
}
