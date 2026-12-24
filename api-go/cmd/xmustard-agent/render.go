package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"unicode"

	"xmustard/api-go/internal/agentloop"
)

// renderer prints a run's events as text or as JSON lines.
type renderer struct {
	w       io.Writer
	json    *json.Encoder // nil in text mode
	midLine bool
	args    string // of the call whose result comes next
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
	if r.json != nil {
		return r.json.Encode(e)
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
	case agentloop.EventOutcome:
		s := "outcome: " + string(e.Outcome)
		if e.Detail != "" {
			s += ": " + printable(e.Detail, false)
		}
		return r.line(s)
	}
	return nil
}

func (r *renderer) text(s string) error {
	if s == "" {
		return nil
	}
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
