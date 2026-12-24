package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"xmustard/api-go/internal/agentloop"
)

const (
	maxInput = 64 << 10 // one prompt, continuation lines included; agentloop's own bound
	// exitWindow is how soon a second Ctrl-C must follow to leave without waiting.
	exitWindow = 2 * time.Second
)

const helpText = `/help    this list
/exit    leave (also /quit, or end of input)
/clear   forget the conversation; the next prompt fetches repository state and memory again
/usage   tokens and times of this session's model requests
/tools   the tools offered to the orchestrator
/model   the models in use
A line ending in \ continues on the next line. A prompt that must begin with / takes a space before it.
Ctrl-C cancels a running turn; at the prompt, or pressed twice, it leaves.
`

// console is the command's surroundings beyond its two output streams.
type console struct {
	in       io.Reader
	terminal bool // both stdin and stdout are terminals: show a prompt
	color    bool
	// signals moves the ending signals from run's context to the returned channel, so an
	// interrupt can end a turn instead of the process.
	signals func() <-chan os.Signal
}

// isTerminal reports whether f is a character device other than the null device, which
// is all that can be told without an ioctl per platform.
func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(st, null)
}

// inputLine is one line of input without its line end.
type inputLine struct {
	text    string
	tooLong bool // text is empty
	more    bool // it ended in a backslash, which is removed
}

// lineReader reads bounded lines in the background: a read from a terminal cannot be
// interrupted, and Ctrl-C has to work while one waits.
type lineReader struct {
	lines chan inputLine // closed at the end of input
	err   error          // why, unless it was the end; read after lines is closed
}

func readLines(in io.Reader, quit <-chan struct{}) *lineReader {
	l := &lineReader{lines: make(chan inputLine)}
	go func() {
		defer close(l.lines)
		br := bufio.NewReaderSize(in, 4<<10)
		for {
			line, err := readLine(br)
			if err != nil && !errors.Is(err, io.EOF) {
				l.err = err
				return
			}
			if err == nil || line != (inputLine{}) {
				select {
				case l.lines <- line:
				case <-quit:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return l
}

func readLine(br *bufio.Reader) (inputLine, error) {
	var buf []byte
	tooLong := false
	for {
		part, err := br.ReadSlice('\n')
		buf = append(buf, part...)
		if len(buf) > maxInput+3 { // room for \, CR and LF
			tooLong = true
			buf = append(buf[:0], buf[len(buf)-3:]...) // enough to see how the line ends
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		s := strings.TrimSuffix(strings.TrimSuffix(string(buf), "\n"), "\r")
		s, more := strings.CutSuffix(s, `\`)
		if tooLong || len(s) > maxInput {
			return inputLine{tooLong: true, more: more}, err
		}
		return inputLine{text: strings.ToValidUTF8(s, "\uFFFD"), more: more}, err
	}
}

// draft is a prompt being put together from continued lines.
type draft struct {
	text    strings.Builder
	open    bool
	tooLong bool // dropped, but its remaining lines still belong to it
}

func (d *draft) add(l inputLine) {
	if l.tooLong || d.text.Len()+len(l.text)+1 > maxInput+1 {
		d.tooLong = true
		d.text.Reset()
	}
	if !d.tooLong {
		if d.open {
			d.text.WriteByte('\n')
		}
		d.text.WriteString(l.text)
	}
	d.open = true
}

// repl holds one interactive run of the command.
type repl struct {
	con     console
	cfg     agentloop.Config
	session *agentloop.Session
	out     *renderer
	notes   io.Writer // command output: stdout, or stderr while stdout carries JSON
	errs    io.Writer
}

func (r *repl) complain(format string, args ...any) {
	fmt.Fprintf(r.errs, "xmustard-agent: "+format+"\n", args...)
}

// run reads prompts until the end of input, /exit or an interrupt. idle is false when a
// turn was left running, whose session and connection must then not be touched.
func (r *repl) run(ctx context.Context, signals <-chan os.Signal) (code int, idle bool) {
	quit := make(chan struct{})
	defer close(quit)
	input := readLines(r.con.in, quit)
	if r.con.terminal {
		fmt.Fprintln(r.notes, r.out.dim(fmt.Sprintf("%s in %s; /help lists the commands", oneLine(r.models(), 200), oneLine(r.cfg.Root, 200))))
	}
	var d draft
	for {
		if r.out.failed() != nil {
			return exitFailed, true // nobody reads the answers
		}
		if r.con.terminal {
			prompt := "> "
			if d.open {
				prompt = "| "
			}
			fmt.Fprint(r.notes, prompt)
		}
		var line inputLine
		var more bool
		select {
		case sig := <-signals:
			r.newline()
			if sig == os.Interrupt && d.open {
				d = draft{}
				continue
			}
			return exitCancelled, true
		case line, more = <-input.lines:
		}
		if more {
			d.add(line)
			if line.more {
				continue
			}
		} else if !d.open { // input that ends inside a continued prompt still sends it
			r.newline()
			if input.err != nil {
				r.complain("the input cannot be read: %v", input.err)
				return exitFailed, true
			}
			return exitCompleted, true
		}
		text, tooLong := d.text.String(), d.tooLong
		d = draft{}
		switch {
		case tooLong:
			r.complain("the prompt exceeds %d bytes and was not sent", maxInput)
		case strings.TrimSpace(text) == "":
		case strings.HasPrefix(text, "/"):
			if r.command(strings.TrimSpace(text)) {
				return exitCompleted, true
			}
		default:
			if code, idle, end := r.turn(ctx, signals, text); end {
				return code, idle
			}
		}
	}
}

// newline moves a terminal off the prompt's line.
func (r *repl) newline() {
	if r.con.terminal {
		fmt.Fprintln(r.notes)
	}
}

// turn runs one turn and handles signals while it lasts. end says that the command ends.
func (r *repl) turn(ctx context.Context, signals <-chan os.Signal, text string) (code int, idle, end bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type finished struct {
		res agentloop.Result
		err error
	}
	done := make(chan finished, 1)
	began := time.Now()
	go func() {
		res, err := r.session.Turn(ctx, text)
		done <- finished{res, err}
	}()
	var last time.Time // of an interrupt
	leaving := false
	for {
		select {
		case sig := <-signals:
			if leaving || (!last.IsZero() && time.Since(last) <= exitWindow) {
				r.newline()
				return exitCancelled, false, true
			}
			if sig == os.Interrupt {
				last = time.Now()
				r.out.note("cancelling; Ctrl-C again leaves at once")
			} else {
				leaving = true // asked to end, but the turn's command is stopped first
			}
			cancel()
		case f := <-done:
			if f.err != nil {
				r.complain("%v", f.err)
			} else {
				r.out.turnDone(f.res, time.Since(began))
			}
			return exitCancelled, true, leaving
		}
	}
}

func (r *repl) models() string {
	sister := r.cfg.Sister
	if sister == "" {
		sister = "none, so no task tool"
	}
	return "orchestrator " + r.cfg.Orchestrator + ", sister " + sister
}

// command runs a slash command and reports whether it ends the session. Nothing that
// starts with a slash reaches the model: a mistyped command would cost a turn.
func (r *repl) command(line string) (exit bool) {
	switch line {
	case "/exit", "/quit":
		return true
	case "/help":
		fmt.Fprint(r.notes, helpText)
	case "/model":
		fmt.Fprintln(r.notes, printable(r.models(), false))
	case "/tools":
		t := tabwriter.NewWriter(r.notes, 0, 4, 2, ' ', 0)
		for _, tool := range r.session.Tools() {
			fmt.Fprintf(t, "%s\t%s\n", oneLine(tool.Name, 64), oneLine(tool.Description, 90))
		}
		_ = t.Flush()
	case "/usage":
		rows := r.session.Usage()
		if len(rows) == 0 {
			fmt.Fprintln(r.notes, "no model requests in this session yet")
		}
		writeUsage(r.notes, agentloop.Result{Usage: rows})
	case "/clear":
		next, err := agentloop.NewSession(r.cfg)
		if err != nil {
			r.complain("the session was kept: %v", err)
			return false
		}
		r.session.Close()
		r.session = next
		fmt.Fprintln(r.notes, "new session")
	default:
		r.complain("unknown command %s; /help lists the commands", oneLine(line, 60))
	}
	return false
}
