package agentloop

import (
	"path"
	"regexp"
	"strings"
)

// Merging and publishing stay with a human (AGENTS.md: human final merge authority), so
// the bash tool refuses commands that push, merge or edit branch protection. The check
// reads the command as a shell would, because `git -C . push`, `"git" 'push'` and
// `bash -c "git push"` are the same command to it.
//
// This is a refusal for a cooperating model, not containment: a script or a program can
// still run git. pushBlockEnv in bash.go is the second layer for pushes.

const maxGuardDepth = 8

type word struct {
	text    string
	dynamic bool // holds an expansion, so its value is unknown here
}

// refuseCommand returns why src may not run, or "".
func refuseCommand(src string) string { return refuseSource(src, 0) }

func refuseSource(src string, depth int) string {
	if depth > maxGuardDepth {
		return "the command nests too many shells to be checked"
	}
	p := &shellReader{src: src}
	p.list(0)
	for _, c := range p.cmds {
		if why := refuseWords(c, src, depth); why != "" {
			return why
		}
	}
	return ""
}

// shellReader splits a command line into simple commands. It follows quoting,
// substitutions and separators; anything it does not model (arithmetic, here-document
// bodies) is read as commands too, which can only refuse more.
type shellReader struct {
	src  string
	pos  int
	cmds [][]word
}

func (p *shellReader) list(end byte) {
	var (
		cur        []word
		buf        strings.Builder
		in, dyn    bool
		skipTarget bool // the next word is a redirection target
	)
	endWord := func() {
		if !in {
			return
		}
		if skipTarget {
			skipTarget = false
		} else {
			cur = append(cur, word{buf.String(), dyn})
		}
		buf.Reset()
		in, dyn = false, false
	}
	endCmd := func() {
		endWord()
		skipTarget = false
		if len(cur) > 0 {
			p.cmds = append(p.cmds, cur)
			cur = nil
		}
	}
	defer endCmd()
	peek := func(n int) byte {
		if p.pos+n < len(p.src) {
			return p.src[p.pos+n]
		}
		return 0
	}
	dollar := func() { // at '$'
		in, dyn = true, true
		if peek(1) == '(' {
			p.pos += 2
			p.list(')')
			return
		}
		buf.WriteByte('$')
		p.pos++
	}
	backtick := func() {
		in, dyn = true, true
		p.pos++
		p.list('`')
	}
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if end != 0 && c == end {
			p.pos++
			return
		}
		switch c {
		case ' ', '\t', '\r':
			endWord()
			p.pos++
		case '\n', ';', '|':
			endCmd()
			p.pos++
		case '&':
			if peek(1) == '>' || (p.pos > 0 && p.src[p.pos-1] == '>') { // &> and >&
				p.pos++
				continue
			}
			endCmd()
			p.pos++
		case '(':
			endCmd()
			p.pos++
			p.list(')')
		case ')':
			endCmd()
			p.pos++
		case '<', '>':
			if peek(1) == '(' { // process substitution
				in, dyn = true, true
				p.pos += 2
				p.list(')')
				continue
			}
			if strings.HasPrefix(p.src[p.pos:], "<<<") {
				endWord() // the here-string stays a word: it is what a shell would run
				p.pos += 3
				continue
			}
			if isDigits(buf.String()) {
				buf.Reset()
				in = false
			}
			endWord()
			for p.pos < len(p.src) && (p.src[p.pos] == '<' || p.src[p.pos] == '>') {
				p.pos++
			}
			skipTarget = true
		case '#':
			if in {
				buf.WriteByte(c)
				p.pos++
				continue
			}
			for p.pos < len(p.src) && p.src[p.pos] != '\n' {
				p.pos++
			}
		case '\\':
			p.pos++
			if p.pos < len(p.src) {
				if p.src[p.pos] != '\n' {
					in = true
					buf.WriteByte(p.src[p.pos])
				}
				p.pos++
			}
		case '\'':
			in = true
			p.pos++
			for p.pos < len(p.src) && p.src[p.pos] != '\'' {
				buf.WriteByte(p.src[p.pos])
				p.pos++
			}
			p.pos++
		case '"':
			in = true
			p.pos++
			for p.pos < len(p.src) && p.src[p.pos] != '"' {
				switch q := p.src[p.pos]; {
				case q == '\\' && peek(1) != 0:
					if peek(1) != '\n' {
						buf.WriteByte(peek(1))
					}
					p.pos += 2
				case q == '$':
					dollar()
				case q == '`':
					backtick()
				default:
					buf.WriteByte(q)
					p.pos++
				}
			}
			p.pos++
		case '$':
			dollar()
		case '`':
			backtick()
		default:
			in = true
			buf.WriteByte(c)
			p.pos++
		}
	}
}

func isDigits(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

var (
	assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	// fed matches a refused command in text a shell reads from its standard input.
	fed = regexp.MustCompile(`\bgit\b[^\n;|&]*\b(push|merge|pull)\b|\bgh\b[^\n;|&]*\bmerge\b`)
	// Writes to these GitHub API paths merge, protect or move a branch.
	protectedAPI     = regexp.MustCompile(`(?i)/protection\b|rulesets|/merge\b|/merges\b|merge-upstream|/git/refs`)
	protectedGraphQL = regexp.MustCompile(`(?i)mergePullRequest|mergeBranch|AutoMerge|enqueuePullRequest|BranchProtection|Ruleset|(update|create|delete)Refs?\b`)
)

var reserved = set("{", "}", "!", "if", "then", "else", "elif", "fi", "do", "done", "while", "until", "time", "coproc")
var wrappers = set("env", "sudo", "doas", "command", "builtin", "exec", "nohup", "nice", "ionice", "timeout", "stdbuf",
	"setsid", "xargs", "parallel", "watch", "find", "busybox", "chroot", "script", "unbuffer", "caffeinate", "arch")
var shells = set("sh", "bash", "zsh", "dash", "ksh", "fish", "eval", "source", ".")

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// program is the name a word runs: its base name, folded because macOS file systems
// find git under any case.
func program(w word) string { return strings.ToLower(path.Base(w.text)) }

func refuseWords(ws []word, src string, depth int) string {
	for len(ws) > 0 && (reserved[ws[0].text] || assignment.MatchString(ws[0].text)) {
		ws = ws[1:]
	}
	if len(ws) == 0 {
		return ""
	}
	args := ws[1:]
	name := program(ws[0])
	switch {
	case ws[0].dynamic:
		for _, a := range args {
			if a.text == "push" || a.text == "merge" {
				return "a command whose name is an expansion cannot be checked for " + a.text
			}
		}
	case name == "git" || name == "hub":
		return refuseGit(args)
	case name == "gh":
		return refuseGh(args)
	case shells[name]:
		operand := false
		var joined []string
		for _, a := range args {
			operand = operand || !strings.HasPrefix(a.text, "-")
			joined = append(joined, a.text)
			if why := refuseSource(a.text, depth+1); why != "" {
				return why
			}
		}
		if name == "eval" {
			return refuseSource(strings.Join(joined, " "), depth+1)
		}
		if !operand && fed.MatchString(src) {
			return "a shell reading its input may not push or merge"
		}
	case wrappers[name]:
		for i, a := range args {
			if n := program(a); n == "git" || n == "gh" || n == "hub" || shells[n] || wrappers[n] || a.dynamic {
				if why := refuseWords(args[i:], src, depth); why != "" {
					return why
				}
			}
		}
	}
	for _, a := range args {
		if strings.Contains(a.text, "api.github.com") && (protectedAPI.MatchString(a.text) || protectedGraphQL.MatchString(src)) {
			return "merging and branch protection are left to a human"
		}
	}
	return ""
}

var gitValueFlags = set("-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--config-env", "--attr-source", "--exec-path")

func refuseGit(args []word) string {
	const human = "; a human pushes and merges"
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i].text, "-"); i++ {
		if gitValueFlags[args[i].text] {
			if i+1 < len(args) && isAlias(args[i+1].text) {
				return "git aliases may hide a push or a merge" + human
			}
			i++
		}
	}
	if i >= len(args) {
		return ""
	}
	sub, rest := args[i], args[i+1:]
	if sub.dynamic {
		return "a git subcommand that is an expansion cannot be checked" + human
	}
	switch sub.text {
	case "push", "send-pack", "http-push":
		return "git " + sub.text + " is refused" + human
	case "merge", "pull": // pull merges
		return "git " + sub.text + " is refused" + human
	case "subtree", "svn":
		for _, a := range rest {
			switch a.text {
			case "push", "merge", "pull", "dcommit":
				return "git " + sub.text + " " + a.text + " is refused" + human
			}
		}
	case "config":
		for j, a := range rest {
			if isAlias(a.text) && j+1 < len(rest) {
				return "git aliases may hide a push or a merge" + human
			}
		}
	}
	return ""
}

func isAlias(s string) bool { return strings.HasPrefix(strings.ToLower(s), "alias.") }

func refuseGh(args []word) string {
	const human = "merging and branch protection are left to a human"
	var pos []word
	write, method := false, ""
	var all strings.Builder
	for i := 0; i < len(args); i++ {
		t := args[i].text
		all.WriteString(t + "\n")
		next := func() string {
			if i+1 < len(args) {
				i++
				all.WriteString(args[i].text + "\n")
				return args[i].text
			}
			return ""
		}
		switch {
		case t == "-R" || t == "--repo" || t == "--hostname":
			next()
		case t == "-X" || t == "--method":
			method = next()
		case strings.HasPrefix(t, "--method="):
			method = strings.TrimPrefix(t, "--method=")
		case strings.HasPrefix(t, "-X"):
			method = strings.TrimPrefix(strings.TrimPrefix(t, "-X"), "=")
		case t == "-f" || t == "-F" || t == "--field" || t == "--raw-field" || t == "--input":
			write = true
			next()
		case strings.HasPrefix(t, "-f") || strings.HasPrefix(t, "-F") || strings.HasPrefix(t, "--field=") ||
			strings.HasPrefix(t, "--raw-field=") || strings.HasPrefix(t, "--input="):
			write = true
		case strings.HasPrefix(t, "-"):
		default:
			pos = append(pos, args[i])
		}
	}
	at := func(i int) word {
		if i < len(pos) {
			return pos[i]
		}
		return word{}
	}
	if at(0).dynamic || (at(0).text == "pr" && at(1).dynamic) {
		return "a gh subcommand that is an expansion cannot be checked; " + human
	}
	switch at(0).text {
	case "pr":
		if at(1).text == "merge" {
			return "gh pr merge is refused: " + human
		}
	case "repo":
		if at(1).text == "sync" {
			return "gh repo sync is refused: it moves branches"
		}
	case "alias":
		if at(1).text == "set" || at(1).text == "import" {
			return "gh aliases may hide a merge; " + human
		}
	case "api":
		if method != "" {
			write = !strings.EqualFold(method, "GET") && !strings.EqualFold(method, "HEAD")
		}
		if at(1).text == "graphql" {
			if protectedGraphQL.MatchString(all.String()) {
				return "gh api graphql mutation is refused: " + human
			}
		} else if write && protectedAPI.MatchString(at(1).text) {
			return "gh api write is refused: " + human
		}
	}
	return ""
}
