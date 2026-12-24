package agentloop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	maxCommandBytes    = 32 << 10
	defaultBashTimeout = 120 * time.Second
	maxBashTimeout     = 600 * time.Second
	// A stopped command gets SIGTERM, this long, then SIGKILL (harness design 10.1).
	killGrace = 5 * time.Second
)

// runBash runs command in dir and returns its bounded output. ok is false for a refusal,
// a timeout and a nonzero exit.
func runBash(ctx context.Context, dir, command string, timeout time.Duration) (out string, ok bool) {
	if strings.TrimSpace(command) == "" {
		return "bash: command is required", false
	}
	if len(command) > maxCommandBytes {
		return fmt.Sprintf("bash: the command exceeds %d bytes", maxCommandBytes), false
	}
	if why := refuseCommand(command); why != "" {
		return "refused: " + why, false
	}
	if timeout <= 0 {
		timeout = defaultBashTimeout
	}
	timeout = min(timeout, maxBashTimeout)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "bash", "--noprofile", "--norc", "-c", command)
	cmd.Dir = dir
	cmd.Env = commandEnv(os.Environ())
	buf := &headTail{limit: maxToolResult - 512} // room for the status line
	cmd.Stdout, cmd.Stderr = buf, buf
	cmd.WaitDelay = killGrace
	ownGroup(cmd)
	cmd.Cancel = func() error { return signalGroup(cmd, false) }
	err := cmd.Run()
	if cmd.Process != nil {
		_ = signalGroup(cmd, true) // what the command left running ends with it
	}
	out = buf.String()
	note := func(s string) string {
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		return out + "[" + s + "]"
	}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return note("cancelled"), false
	case runCtx.Err() != nil:
		return note(fmt.Sprintf("timed out after %s", timeout)), false
	case err == nil:
		return note("exit 0"), true
	case errors.Is(err, exec.ErrWaitDelay):
		return note("exit 0; background processes were stopped"), true
	case errors.As(err, &exit):
		return note("exit " + strconv.Itoa(exit.ExitCode())), false
	}
	return note("could not run: " + err.Error()), false
}

var secretNames = []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "APIKEY", "API_KEY", "ACCESS_KEY", "PRIVATE_KEY", "CREDENTIAL"}

// commandEnv is the environment of a model's command: the caller's, without xMustard's
// settings and without variables named like credentials, and with pushes disabled.
func commandEnv(environ []string) []string {
	var env []string
	configs := 0
next:
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		up := strings.ToUpper(name)
		if strings.HasPrefix(up, "XMUSTARD_") {
			continue
		}
		for _, s := range secretNames {
			if strings.Contains(up, s) {
				continue next
			}
		}
		if name == "GIT_CONFIG_COUNT" {
			configs, _ = strconv.Atoi(value)
			continue
		}
		env = append(env, kv)
	}
	return append(env, append(pushBlockEnv(max(configs, 0)), "GIT_TERMINAL_PROMPT=0")...)
}

// pushBlockEnv rewrites every push URL to a transport that does not exist, so a push the
// command check did not see (in a script, a Makefile, an alias) fails as well. A remote
// with an explicit pushurl is not rewritten.
func pushBlockEnv(n int) []string {
	i := strconv.Itoa(n)
	return []string{
		"GIT_CONFIG_COUNT=" + strconv.Itoa(n+1),
		"GIT_CONFIG_KEY_" + i + "=url.xmustard-refuses-push://.pushInsteadOf",
		"GIT_CONFIG_VALUE_" + i + "=",
	}
}

// headTail keeps the first third and the last two thirds of what fits its limit: a
// failing command says what matters at its end.
type headTail struct {
	limit   int
	head    []byte
	tail    []byte // ring once full
	at      int
	dropped int
}

func (h *headTail) Write(p []byte) (int, error) {
	n := len(p)
	headCap, tailCap := h.limit/3, h.limit-h.limit/3
	if room := headCap - len(h.head); room > 0 {
		k := min(room, len(p))
		h.head = append(h.head, p[:k]...)
		p = p[k:]
	}
	if len(p) > tailCap {
		h.dropped += len(p) - tailCap
		p = p[len(p)-tailCap:]
	}
	if room := tailCap - len(h.tail); room > 0 {
		k := min(room, len(p))
		h.tail = append(h.tail, p[:k]...)
		p = p[k:]
	}
	h.dropped += len(p)
	for len(p) > 0 {
		k := copy(h.tail[h.at:], p)
		p = p[k:]
		h.at = (h.at + k) % len(h.tail)
	}
	return n, nil
}

func (h *headTail) String() string {
	var b strings.Builder
	b.Write(h.head)
	if h.dropped > 0 {
		fmt.Fprintf(&b, "\n[... %d bytes left out ...]\n", h.dropped)
	}
	b.Write(h.tail[h.at:])
	b.Write(h.tail[:h.at])
	return b.String()
}
