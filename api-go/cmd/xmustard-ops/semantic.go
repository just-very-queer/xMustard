package main

import (
	"flag"
	"fmt"
	"strings"

	"xmustard/api-go/internal/workspaceops"
)

// The semantic intent lane's operator surface (WS-N34, OQ-N34 default off). Nothing here
// enables the lane: `enable` prints the non-bypassable egress notice and records the
// acknowledgement, and the lane still needs the operator-only switch, a provider and a
// recorded fixture. A repository file cannot call any of it, and no argument names a
// model, endpoint or threshold.
//
//	semantic status  [--data-dir DIR]            the switch, notice and held reason
//	semantic enable  [--data-dir DIR] [--yes]    print the notice; record the acceptance
//	semantic disable [--data-dir DIR]            clear the recorded acceptance

// semanticCommands are the top-level subcommands this file adds to xmustard-ops.
var semanticCommands = map[string]func(opsEnv, []string) int{
	"semantic": runSemantic,
}

func runSemantic(e opsEnv, args []string) int {
	usage := "usage: xmustard-ops semantic <status|enable|disable> [--data-dir DIR] [--yes]"
	if len(args) == 0 {
		return e.usage(usage)
	}
	action := args[0]
	fs := flag.NewFlagSet("xmustard-ops semantic "+action, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	dataDir := fs.String("data-dir", envOr(e.getenv, "XMUSTARD_DATA_DIR", "../backend/data"), "xMustard data directory")
	yes := fs.Bool("yes", false, "accept the egress notice without prompting (non-interactive)")
	if fs.Parse(args[1:]) != nil || fs.NArg() > 0 {
		return e.usage(usage)
	}
	switch action {
	case "status":
		state := workspaceops.SemanticStatus(*dataDir)
		return e.emit(state)
	case "enable":
		// The notice is printed every time; a non-interactive acceptance still needs
		// --yes, so an automated caller records that it saw the text it was given.
		fmt.Fprintln(e.stderr, workspaceops.SemanticNotice)
		if !*yes {
			if e.confirm == nil {
				fmt.Fprintln(e.stderr, "semantic enable: no terminal to prompt on; pass --yes to record the notice")
				return exitError
			}
			line, err := e.confirm("Acknowledge the egress notice above? Type yes to record it: ")
			if err != nil {
				return e.fail(err)
			}
			if !strings.EqualFold(strings.TrimSpace(line), "yes") {
				fmt.Fprintln(e.stderr, "semantic enable: not acknowledged; nothing changed")
				return exitError
			}
		}
		record, err := workspaceops.RecordSemanticNotice(*dataDir)
		if err != nil {
			return e.fail(err)
		}
		fmt.Fprintln(e.stderr, "semantic enable: notice acknowledged; the lane still needs "+workspaceops.SemanticEnabledEnv+"=1, a provider and a recorded fixture")
		return e.emit(record)
	case "disable":
		if err := workspaceops.ClearSemanticNotice(*dataDir); err != nil {
			return e.fail(err)
		}
		return e.emit(workspaceops.SemanticStatus(*dataDir))
	default:
		return e.usage(usage)
	}
}
