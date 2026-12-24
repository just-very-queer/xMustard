package agentloop

import "testing"

func TestBashRefusals(t *testing.T) {
	for _, cmd := range []string{
		"git push",
		"git push origin main",
		"git push --force-with-lease",
		"git push -f",
		"git merge feature",
		"git pull",
		"git -C /some/repo push",
		"git -C 'a dir' merge x",
		"git -c user.name=x -C . --no-pager push",
		"git --git-dir=.git --work-tree . push",
		"git --git-dir .git push",
		`"git" push`,
		`git "push"`,
		`git 'pu'sh`,
		`g\it push`,
		`git p""ush origin`,
		"git \\\n push",
		"/usr/bin/git push",
		"GIT push",
		"GIT_SSH_COMMAND=x git push",
		"cd sub && git push",
		"make test; git push",
		"make test || git merge x",
		"git status | cat & git push",
		"git status\ngit push",
		"(git push)",
		"{ git push; }",
		"if true; then git push; fi",
		"! git push",
		"echo $(git push)",
		"echo \"$(git push)\"",
		"echo `git push`",
		"cat <(git push)",
		"git push 2>&1 | tee log",
		"2>/dev/null git push",
		"env A=1 git push",
		"sudo -u me git push",
		"timeout 5 git push",
		"echo main | xargs git push origin",
		"find . -maxdepth 0 -exec git push ;",
		"nohup env git merge x",
		`bash -c "git push"`,
		`bash -lc 'cd x && git -C . push'`,
		`sh -c "bash -c 'git push'"`,
		`eval git push`,
		`eval "git" "push"`,
		`echo "git push" | sh`,
		"bash <<EOF\ngit push\nEOF",
		`bash <<< "git push"`,
		"git -c alias.p=push p",
		"git config alias.p push",
		"git config --global alias.m merge",
		"git $SUB origin",
		"$GIT push",
		"git subtree push --prefix=x origin main",
		"git send-pack origin",
		"gh pr merge 5",
		"gh pr merge --admin --squash 5",
		"gh -R o/r pr merge 5",
		"gh pr -R o/r merge 5",
		`gh "pr" 'merge' 5`,
		"gh alias set m 'pr merge'",
		"gh api -X PUT repos/o/r/pulls/5/merge",
		"gh api repos/o/r/branches/main/protection -X DELETE",
		"gh api --method=PUT repos/o/r/branches/main/protection --input p.json",
		"gh api repos/o/r/rulesets -f name=x",
		"gh api -XPATCH repos/o/r/git/refs/heads/main -f sha=x -F force=true",
		"gh api graphql -f query='mutation{mergePullRequest(input:{}){clientMutationId}}'",
		"gh api graphql -f query='mutation{deleteBranchProtectionRule(input:{}){clientMutationId}}'",
		"curl -X PUT https://api.github.com/repos/o/r/pulls/5/merge",
		"curl -X DELETE https://api.github.com/repos/o/r/branches/main/protection",
	} {
		if refuseCommand(cmd) == "" {
			t.Errorf("allowed: %q", cmd)
		}
	}
}

func TestBashAllows(t *testing.T) {
	for _, cmd := range []string{
		"go test ./...",
		"git status",
		"git -C sub log --oneline -5",
		"git diff HEAD -- a.go 2>&1 | head -50",
		"git merge-base main HEAD",
		"git merge-tree a b",
		"git stash push -m wip",
		"git commit -am 'explain git push and merge'",
		"git log --grep='merge'",
		"git branch push",
		`echo "git push"`,
		"grep -rn 'git merge' docs",
		"git config --get alias.p",
		"python3 -m unittest -q # then git push",
		"ls push merge",
		"npm run build && npm test",
		"for f in *.go; do gofmt -l $f; done",
		"gh pr view 5",
		"gh pr list --search merge",
		"gh api repos/o/r/branches/main/protection",
		"gh api -X GET repos/o/r/rulesets -f per_page=5",
		"timeout 60 go test ./...",
		"echo $((1+2))",
		"",
	} {
		if why := refuseCommand(cmd); why != "" {
			t.Errorf("refused %q: %s", cmd, why)
		}
	}
}

func TestGuardTerminatesOnBrokenInput(t *testing.T) {
	for _, cmd := range []string{"'", `"`, "$(", "`", "((((", "a\\", `"$(`, "<", "<<<", "bash -c 'bash -c \"bash -c", ")))"} {
		refuseCommand(cmd)
	}
}

func FuzzGuard(f *testing.F) {
	f.Add(`bash -c "git $(x) push"`)
	f.Fuzz(func(t *testing.T, s string) { refuseCommand(s) })
}
