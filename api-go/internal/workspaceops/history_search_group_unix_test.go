//go:build darwin || linux

package workspaceops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A history Git child runs as its own process-group leader, and a descendant it leaves
// behind ends with the call: `exec.CommandContext` alone kills only the direct child, so
// a grandchild that inherited stdout would survive the answer (it keeps `cmd.Wait`
// blocked to `WaitDelay`, which reports a failure, but the process itself outlives the
// call and is invisible to the budget gate's process bound). This runs `runGitStream`
// through a `git` shim on PATH that starts a marked background process and exits; the
// background process must be gone when the call returns.
func TestHistoryGitChildEndsItsProcessGroup(t *testing.T) {
	_, _, root, _ := historyRepo(t)
	marker := "xmustard-history-group-probe-" + strings.Repeat("9", 8)
	shimDir := t.TempDir()
	probe := "#!/bin/sh\nwhile :; do sleep 1; done\n"
	if err := os.WriteFile(filepath.Join(shimDir, "probe"), []byte(probe), 0o755); err != nil {
		t.Fatal(err)
	}
	shim := "#!/bin/sh\n" + filepath.Join(shimDir, "probe") + " " + marker + " &\necho started\n"
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	// exec.CommandContext resolves the program with the *parent's* PATH, not cmd.Env
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, _, _, err := runGitStream(context.Background(), root, []string{"log", "-n", "1"}, 4096)
	if !strings.Contains(string(out), "started") {
		t.Fatalf("the shim must have run (out %q, err %v)", out, err)
	}
	// Wait returns at WaitDelay with the shim gone; the group kill is what ends the
	// background process, so poll briefly for the reaper rather than race it
	deadline := time.Now().Add(3 * time.Second)
	for {
		if !processWithMarkerRunning(t, marker) {
			return
		}
		if time.Now().After(deadline) {
			_ = exec.Command("pkill", "-f", marker).Run()
			t.Fatalf("a descendant of the history child outlived the call (%s still running)", marker)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// processWithMarkerRunning reports whether any live process's command line holds marker.
func processWithMarkerRunning(t *testing.T, marker string) bool {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "args=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		// the probe itself runs `ps`, whose own line repeats the marker only if the
		// shell expanded it; skip lines that are ps
		if strings.Contains(line, marker) && !strings.Contains(line, "ps -A") {
			return true
		}
	}
	return false
}
