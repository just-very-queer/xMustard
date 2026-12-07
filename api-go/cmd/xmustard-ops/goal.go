package main

import (
	"xmustard/api-go/internal/workspaceops"
)

// `xmustard-ops goal approve <workspace_id> <goal_id> [--note TEXT] [--token-file PATH]
// [--data-dir DIR]` is the local human-approval path for a goal whose verification
// was skipped or timed out (WS-N27, "skip is not approve"). It authenticates the
// caller's token exactly the way the other approver commands do
// (workspaceops.AuthorizeHumanApprover: kind human, human-approver role, workspace
// scoped, a presence-only token only when typed at the terminal), then hands the
// token to the core, which authenticates it a second time against the token store
// before it records anything. No path records an approval from an asserted name.
//
// The goal may also be approved over HTTP: PATCH `…/status` with `human_approved`
// and `status: "complete"`. That route refuses open mode and non-human principals,
// and the core re-proves the bearer token the same way.

// goalCommands are the goal subcommands this file adds to xmustard-ops.
var goalCommands = map[string]func(opsEnv, []string) int{
	"approve": runGoalApprove,
}

// runGoalCommands dispatches `xmustard-ops goal <subcommand> ...`.
func runGoalCommands(e opsEnv, args []string) int {
	if len(args) == 0 {
		return e.usage("usage: xmustard-ops goal <approve> ...")
	}
	if run, ok := goalCommands[args[0]]; ok {
		return run(e, args[1:])
	}
	return e.usage("usage: xmustard-ops goal <approve> ...")
}

// runGoalApprove approves a skipped/unverified goal as a human approver.
func runGoalApprove(e opsEnv, args []string) int {
	usage := "usage: xmustard-ops goal approve <workspace_id> <goal_id> [--note TEXT] [--token-file PATH] [--data-dir DIR]"
	if len(args) < 2 {
		return e.usage(usage)
	}
	workspaceID, goalID := args[0], args[1]
	fs, af := e.approverFlagSet("goal approve")
	note := fs.String("note", "", "why the skipped/unverified goal may complete")
	if fs.Parse(args[2:]) != nil || fs.NArg() > 0 {
		return e.usage(usage)
	}
	// Authenticate here first, so the local command refuses with the same typed
	// errors as the other approver commands and audits its own denial; the core
	// re-checks the same token afterwards.
	raw, source, err := e.approverToken(*af.tokenFile)
	if err != nil {
		return e.fail(err)
	}
	if _, err := workspaceops.AuthorizeHumanApprover(*af.dataDir, workspaceID, raw, source); err != nil {
		return e.fail(err)
	}
	goal, err := workspaceops.ApproveGoal(*af.dataDir, workspaceID, goalID, raw, source, *note)
	if err != nil {
		return e.fail(err)
	}
	return e.emit(goal)
}
