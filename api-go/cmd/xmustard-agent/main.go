// Command xmustard-agent runs xMustard's agent loop on one task (-p) or on the prompts it
// reads from standard input: a model at an OpenAI-compatible endpoint, the running
// xMustard API's tools, and local tools confined to the workspace. See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"xmustard/api-go/internal/agentloop"
	"xmustard/api-go/internal/modelrelay"
	"xmustard/api-go/internal/redact"
)

// Exit statuses.
const (
	exitCompleted = 0
	exitFailed    = 1
	exitUsage     = 2 // the run did not start
	exitLimit     = 3 // a cap or the endpoint's output limit ended the run
	exitCancelled = 130
)

func exitStatus(o agentloop.Outcome) int {
	switch o {
	case agentloop.Completed:
		return exitCompleted
	case agentloop.Cancelled:
		return exitCancelled
	case agentloop.StepCap, agentloop.TokenCap, agentloop.OutputLimit:
		return exitLimit
	}
	return exitFailed
}

type options struct {
	task, workspace                     string
	modelURL, model, sister, keyFile    string
	apiBase, apiToken, workspaceID, key string
	interactive                         bool // no -p
	json, readOnly, noStreamUsage       bool
	maxSteps, maxTokens                 int
}

func main() {
	// a reader that goes away must end the run through the loop, which stops a running
	// command; the default SIGPIPE death would leave that command behind. Caught, not
	// ignored: commands would inherit an ignored signal and `yes | head` would not end.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // a second signal ends the process at once
	terminal := isTerminal(os.Stdin) && isTerminal(os.Stdout)
	os.Exit(run(ctx, os.Args[1:], os.Getenv, console{
		in: os.Stdin, terminal: terminal, color: terminal && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb",
		signals: func() <-chan os.Signal {
			ch := make(chan os.Signal, 4)
			signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
			if !signal.Ignored(syscall.SIGHUP) { // a closed terminal must not leave a command behind
				signal.Notify(ch, syscall.SIGHUP)
			}
			stop()
			return ch
		},
	}, os.Stdout, os.Stderr))
}

func parse(args []string, getenv func(string) string, stderr io.Writer) (options, error) {
	env := func(names ...string) string {
		for _, n := range names {
			if v := strings.TrimSpace(getenv(n)); v != "" {
				return v
			}
		}
		return ""
	}
	var o options
	fs := flag.NewFlagSet("xmustard-agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.task, "p", "", "run this one task and exit; without -p, read prompts from standard input")
	fs.BoolVar(&o.json, "json", false, "print one JSON event per line instead of text")
	fs.StringVar(&o.modelURL, "base-url", env("XMUSTARD_MODEL_BASE_URL"), "model endpoint base, up to /v1 (XMUSTARD_MODEL_BASE_URL)")
	fs.StringVar(&o.model, "model", env("XMUSTARD_ORCHESTRATOR_MODEL"), "orchestrator model (XMUSTARD_ORCHESTRATOR_MODEL)")
	fs.StringVar(&o.sister, "sister-model", env("XMUSTARD_SISTER_MODEL"), "model for delegated work; empty disables delegation (XMUSTARD_SISTER_MODEL)")
	fs.StringVar(&o.keyFile, "api-key-file", "", "file holding the model API key (else XMUSTARD_MODEL_API_KEY)")
	fs.BoolVar(&o.noStreamUsage, "no-stream-usage", false, "do not ask for stream usage, for endpoints that reject stream_options")
	fs.StringVar(&o.apiBase, "api-base", orDefault(env("XMUSTARD_API_BASE"), "http://127.0.0.1:8042"), "xMustard API base (XMUSTARD_API_BASE)")
	fs.StringVar(&o.workspaceID, "workspace-id", env("XMUSTARD_WORKSPACE_ID"), "registered workspace; default: the one containing -workspace (XMUSTARD_WORKSPACE_ID)")
	fs.StringVar(&o.workspace, "workspace", ".", "workspace root directory")
	fs.IntVar(&o.maxSteps, "max-steps", agentloop.DefaultMaxSteps, "model requests per run or interactive turn, helpers included")
	fs.IntVar(&o.maxTokens, "max-tokens", agentloop.DefaultMaxTokens, "input plus output tokens per run or interactive session, helpers included")
	fs.BoolVar(&o.readOnly, "read-only", false, "no edit and no bash; xMustard's read-only mode")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	o.interactive = true
	fs.Visit(func(f *flag.Flag) { // an empty -p is a mistake in a script, not a wish to talk
		if f.Name == "p" {
			o.interactive = false
		}
	})
	o.apiToken = env("XMUSTARD_API_TOKEN", "XMUSTARD_TOKEN") // the Pi adapter's names and order
	switch {
	case fs.NArg() > 0:
		return o, errors.New("unexpected argument; give the task with -p")
	case !o.interactive && strings.TrimSpace(o.task) == "":
		return o, errors.New("the task given with -p is empty")
	case o.modelURL == "":
		return o, errors.New("no model endpoint: set -base-url or XMUSTARD_MODEL_BASE_URL")
	case o.model == "":
		return o, errors.New("no model: set -model or XMUSTARD_ORCHESTRATOR_MODEL")
	case o.maxSteps <= 0 || o.maxTokens <= 0:
		return o, errors.New("-max-steps and -max-tokens must be positive")
	}
	o.key = env("XMUSTARD_MODEL_API_KEY")
	if o.keyFile != "" {
		k, err := readKey(o.keyFile)
		if err != nil {
			return o, err
		}
		o.key = k
	}
	return o, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func readKey(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("the API key file cannot be opened")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 8<<10))
	key := strings.TrimSpace(string(b))
	if err != nil || key == "" {
		return "", errors.New("the API key file holds no key")
	}
	return key, nil
}

func run(ctx context.Context, args []string, getenv func(string) string, con console, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintln(stderr, "xmustard-agent:", err)
		return exitUsage
	}
	o, err := parse(args, getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitCompleted
	}
	if err != nil {
		return fail(err)
	}
	relay, err := modelrelay.New(modelrelay.Config{BaseURL: o.modelURL, APIKey: o.key, NoStreamUsage: o.noStreamUsage})
	if err != nil {
		return fail(err)
	}
	if o.key != "" && sentInClear(o.modelURL) {
		fmt.Fprintln(stderr, "xmustard-agent: warning: the API key and the conversation go to a remote host over plain http")
	}
	root, err := filepath.Abs(o.workspace)
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		return fail(errors.New("the workspace directory does not exist"))
	}
	server, err := agentloop.Connect(ctx, agentloop.XMustardConfig{BaseURL: o.apiBase, Token: o.apiToken,
		WorkspaceID: o.workspaceID, Root: root, ReadOnly: o.readOnly})
	if err != nil {
		if ctx.Err() != nil {
			return exitCancelled
		}
		return fail(err)
	}
	out := newRenderer(stdout, o.json)
	cfg := agentloop.Config{
		Model: relay, Orchestrator: o.model, Sister: o.sister, Server: server, Root: root, ReadOnly: o.readOnly,
		MaxSteps: o.maxSteps, MaxTokens: o.maxTokens, Emit: out.event,
		Secrets: []redact.EnvSecret{{Name: "XMUSTARD_MODEL_API_KEY", Value: o.key}, {Name: "XMUSTARD_API_TOKEN", Value: o.apiToken}},
	}
	if o.interactive {
		return interact(ctx, cfg, server, con, out, stdout, stderr)
	}
	defer server.Close()
	res, err := agentloop.Run(ctx, cfg, o.task)
	if err != nil {
		return fail(err)
	}
	table := stdout
	if o.json { // stdout stays one JSON document per line
		table = stderr
	}
	writeUsage(table, res)
	return exitStatus(res.Outcome)
}

func interact(ctx context.Context, cfg agentloop.Config, server *agentloop.XMustard, con console, out *renderer, stdout, stderr io.Writer) int {
	session, err := agentloop.NewSession(cfg)
	if err != nil {
		server.Close()
		fmt.Fprintln(stderr, "xmustard-agent:", err)
		return exitUsage
	}
	if ctx.Err() != nil {
		session.Close()
		server.Close()
		return exitCancelled
	}
	out.interactive, out.color = true, con.color
	r := &repl{con: con, cfg: cfg, session: session, out: out, notes: stdout, errs: stderr}
	if out.json != nil { // stdout stays one JSON document per line
		r.notes = stderr
	}
	signals := con.signals() // this ends ctx: from here on an interrupt ends a turn
	code, idle := r.run(context.WithoutCancel(ctx), signals)
	if idle {
		r.session.Close()
		server.Close()
	}
	return code
}

// sentInClear reports whether base is plain http to another machine.
func sentInClear(base string) bool {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())
}
