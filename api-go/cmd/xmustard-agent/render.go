package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode"

	"xmustard/api-go/internal/agentloop"
	"xmustard/api-go/internal/modelrelay"
)

// renderer prints a run's events as text or as JSON lines.
type renderer struct {
	w       io.Writer
	json    *json.Encoder // nil in text mode
	midLine bool
	args    string // of the call whose result comes next

	// Interactive mode only.
	interactive bool
	color       bool
	open        string     // the call whose line waits for its result, while nothing followed it
	mu          sync.Mutex // a note can come while the turn's goroutine prints
	err         error      // the first failed write
}

func newRenderer(w io.Writer, asJSON bool) *renderer {
	r := &renderer{w: w}
	if asJSON {
		r.json = json.NewEncoder(w)
		r.json.SetEscapeHTML(false)
	}
	return r
}

func (r *renderer) event(e agentloop.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.print(e)
	if r.err == nil {
		r.err = err
	}
	return err
}

func (r *renderer) print(e agentloop.Event) error {
	if r.json != nil {
		return r.json.Encode(e)
	}
	if r.interactive {
		return r.printInteractive(e)
	}
	main := e.Role == "orchestrator"
	switch e.Type {
	case agentloop.EventTextDelta:
		if main { // a helper's text reaches the reader through the orchestrator's answer
			return r.text(printable(e.Text, true))
		}
	case agentloop.EventToolCall:
		r.args = e.Args
		if e.Tool == "task" { // its result comes after the helper's own lines
			return r.line(fmt.Sprintf("> task %s", oneLine(e.Args, 160)))
		}
	case agentloop.EventToolResult:
		indent := "> "
		if !main {
			indent = "    " + e.Role + " > "
		}
		state := "ok"
		if e.OK == nil || !*e.OK {
			state = "failed: " + oneLine(e.Text, 120)
		}
		args := oneLine(r.args, 100)
		if e.Tool == "task" {
			args = "done"
		}
		return r.line(fmt.Sprintf("%s%s %s (%s, %d bytes, %d ms)", indent, printable(e.Tool, false), args, state, e.Bytes, e.MS))
	case agentloop.EventRetry:
		return r.line(retryLine(e))
	case agentloop.EventOutcome:
		s := "outcome: " + string(e.Outcome)
		if e.Detail != "" {
			s += ": " + printable(e.Detail, false)
		}
		return r.line(s)
	}
	return nil
}

// printInteractive prints a call's line when the call starts and completes it when the
// result comes, unless something was printed in between. It only ever appends, so the
// output is the same in a pipe and in a scrollback.
func (r *renderer) printInteractive(e agentloop.Event) error {
	indent := "> "
	if e.Role != "orchestrator" { // work under a task call
		indent = "    " + e.Role + " > "
	}
	key := e.Role + " " + e.CallID
	switch e.Type {
	case agentloop.EventTextDelta:
		if e.Role == "orchestrator" {
			return r.text(printable(e.Text, true))
		}
	case agentloop.EventToolCall:
		s := r.dim(indent + oneLine(e.Tool, 64) + " " + oneLine(e.Args, 100))
		if r.midLine {
			s = "\n" + s
		}
		err := r.text(s)
		r.open = key
		return err
	case agentloop.EventToolResult:
		state := "ok"
		if e.OK == nil || !*e.OK {
			state = "failed: " + oneLine(e.Text, 120)
		}
		state = fmt.Sprintf("(%s, %s)", state, duration(time.Duration(e.MS)*time.Millisecond))
		if r.open == key {
			return r.text(r.dim(" "+state) + "\n")
		}
		return r.line(r.dim(indent + oneLine(e.Tool, 64) + " done " + state))
	case agentloop.EventRetry:
		return r.line(r.dim(retryLine(e)))
	case agentloop.EventOutcome:
		if e.Outcome == agentloop.Completed {
			return nil
		}
		s := "turn ended: " + string(e.Outcome)
		if e.Detail != "" {
			s += ": " + oneLine(e.Detail, 600)
		}
		if e.Outcome == agentloop.TokenCap || e.Failure == modelrelay.ContextOverflow {
			s += "; /clear starts a new session"
		}
		return r.line(s)
	}
	return nil
}

func retryLine(e agentloop.Event) string {
	return fmt.Sprintf("model call failed (%s); %s in %s", e.Failure, e.Detail, duration(time.Duration(e.MS)*time.Millisecond))
}

// turnDone prints the one-line account of a turn; JSON readers have the usage events.
func (r *renderer) turnDone(res agentloop.Result, took time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.json != nil || r.err != nil {
		return
	}
	in, cached, out, about := 0, 0, 0, ""
	for _, u := range res.Usage {
		in, cached, out = in+u.Input, cached+u.CachedInput, out+u.Output
		if u.Estimated {
			about = "~"
		}
	}
	requests := "requests"
	if len(res.Usage) == 1 {
		requests = "request"
	}
	r.err = r.line(r.dim(fmt.Sprintf("[%d %s, %s%d input (%d cached), %s%d output tokens, %s]",
		len(res.Usage), requests, about, in, cached, about, out, duration(took))))
}

// note prints a remark while a turn runs.
func (r *renderer) note(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.json == nil && r.err == nil {
		r.err = r.line(r.dim(s))
	}
}

func (r *renderer) failed() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

func (r *renderer) dim(s string) string {
	if !r.color {
		return s
	}
	return "\x1b[2m" + s + "\x1b[0m"
}

func duration(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%d ms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1f s", d.Seconds())
}

func (r *renderer) text(s string) error {
	if s == "" {
		return nil
	}
	r.open = ""
	r.midLine = !strings.HasSuffix(s, "\n")
	_, err := io.WriteString(r.w, s)
	return err
}

func (r *renderer) line(s string) error {
	if r.midLine {
		s = "\n" + s
	}
	return r.text(s + "\n")
}

// printable drops control characters: model and tool text must not drive the terminal.
func printable(s string, layout bool) string {
	return strings.Map(func(c rune) rune {
		if layout && (c == '\n' || c == '\t') {
			return c
		}
		if unicode.IsControl(c) || unicode.Is(unicode.Bidi_Control, c) {
			return -1
		}
		return c
	}, s)
}

func oneLine(s string, limit int) string {
	r := []rune(printable(strings.Join(strings.Fields(s), " "), false))
	if len(r) > limit {
		return string(r[:limit]) + "..."
	}
	return string(r)
}

// writeUsage prints one row per model request and a total. "~" marks estimated counts,
// which must not be read as the endpoint's.
func writeUsage(w io.Writer, res agentloop.Result) {
	if len(res.Usage) == 0 {
		return
	}
	fmt.Fprintln(w)
	t := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(t, "#\trole\tmodel\tinput\tcached\toutput\tfirst event\ttotal\tusage\tfailure")
	var in, cached, out int
	counted := "reported"
	for i, u := range res.Usage {
		kind := "reported"
		if u.Estimated {
			kind, counted = "~estimated", "~partly estimated"
		}
		in, cached, out = in+u.Input, cached+u.CachedInput, out+u.Output
		fmt.Fprintf(t, "%d\t%s\t%s\t%d\t%d\t%d\t%d ms\t%d ms\t%s\t%s\n", i+1, u.Role, printable(u.Model, false), u.Input, u.CachedInput, u.Output,
			u.FirstEventMS, u.TotalMS, kind, u.Failure)
	}
	fmt.Fprintf(t, "\ttotal\t\t%d\t%d\t%d\t\t\t%s\t\n", in, cached, out, counted)
	_ = t.Flush()
}
