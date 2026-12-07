package hooks

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync/atomic"
)

// User-configurable hook matchers (WS-N16, OQ-N16 default).
//
// The daemon routes a hook by its event path and, until WS-N16, acted on every call
// that event carries. The fixed matchers the shipped client files carry
// (cursorMatchers, codexMatchers and Claude Code's own hooks.json) belong to the
// clients and stay exactly as they are: Cursor and Codex decide which calls reach the
// daemon, and that contract is untouched. This file adds the daemon's own, optional
// narrowing on top: an operator may say which tools an event's handler acts on, in
// XMUSTARD_HOOK_MATCHERS, and each pattern is parsed and compiled ONCE when the hook
// routes register. The compiled value is immutable and the event hot path only reads
// it; no event compiles a pattern and no event falls back to match-all.
//
// The syntax is the one Codex documents for its own matcher table, so an operator can
// paste a Codex matcher: an empty matcher or "*" matches every call; a
// '|'-joined list of tool names is an exact-match set; anything else is a regular
// expression, compiled with Go's RE2 engine (no lookahead). An invalid pattern, an
// empty alternative, an unknown client or event, or a matcher on an event that carries
// no tool_name is a configuration error: the daemon refuses to start rather than
// silently matching every call.

// MatcherEnv is the environment variable that carries the daemon's hook matchers, a
// JSON array of {"client","event","matcher"} objects.
const MatcherEnv = "XMUSTARD_HOOK_MATCHERS"

const (
	// MaxMatcherEntries bounds the compiled set, so a misconfigured deployment cannot
	// retain an unbounded regexp table (the budget row asks for a measurement only when
	// the cache is large; this cap keeps it small and known).
	MaxMatcherEntries = 1024
	// maxMatcherLen bounds one pattern, in bytes.
	maxMatcherLen = 512
)

// regexMeta are the characters that make a pattern a regular expression rather than a
// '|'-joined list of tool names. '|' is the list separator and is handled first; a
// backslash is an escape and also makes the pattern a regexp.
const regexMeta = `^$.*+?()[]{}\`

// matcherKind is how a compiled matcher decides.
type matcherKind uint8

const (
	matchEveryCall matcherKind = iota
	matchExact
	matchRegexp
)

// Matcher is one compiled, immutable matcher. Its fields are set by CompileMatcher and
// never written after, so concurrent Matches calls are safe without a lock.
type Matcher struct {
	pattern string
	kind    matcherKind
	names   map[string]struct{} // matchExact
	re      *regexp.Regexp      // matchRegexp
}

// String returns the pattern the matcher was compiled from.
func (m *Matcher) String() string {
	if m == nil {
		return ""
	}
	return m.pattern
}

// compiledPatterns counts the patterns this process has parsed and compiled. It moves
// only when a set is built (startup or registration), so a burst of event calls leaves
// it unchanged: that is the row's compile-once evidence, readable without timing.
var compiledPatterns atomic.Int64

// CompiledPatterns is the number of patterns compiled in this process so far. It is
// registration accounting, not an event counter; a test reads it before and after a
// burst to prove nothing recompiles on the hot path.
func CompiledPatterns() int64 { return compiledPatterns.Load() }

// CompileMatcher parses and compiles one matcher pattern. It is called at registration
// (and by the startup check) and never from an event.
func CompileMatcher(pattern string) (*Matcher, error) {
	p := strings.TrimSpace(pattern)
	if p == "" || p == "*" {
		return &Matcher{pattern: p, kind: matchEveryCall}, nil
	}
	if len(p) > maxMatcherLen {
		return nil, fmt.Errorf("matcher is %d bytes; the limit is %d", len(p), maxMatcherLen)
	}
	if names, ok := exactNames(p); ok {
		return &Matcher{pattern: p, kind: matchExact, names: names}, nil
	}
	if !strings.ContainsAny(p, regexMeta) {
		return nil, fmt.Errorf("matcher %q is neither a '|'-joined list of tool names nor a regular expression", p)
	}
	re, err := regexp.Compile(p)
	if err != nil {
		return nil, fmt.Errorf("matcher %q is not a valid regular expression: %v", p, err)
	}
	compiledPatterns.Add(1)
	return &Matcher{pattern: p, kind: matchRegexp, re: re}, nil
}

// exactNames reads a '|'-joined list of tool names. "" is not a name: an empty
// alternative is a mistake, not a wildcard.
func exactNames(p string) (map[string]struct{}, bool) {
	parts := strings.Split(p, "|")
	names := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		if !validToolName(part) {
			return nil, false
		}
		names[part] = struct{}{}
	}
	return names, true
}

// validToolName is the character set of the tool names the clients use (Bash, Read,
// apply_patch, mcp__server__tool, MCP:recall).
func validToolName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_', c == '-', c == '.', c == ':':
		default:
			return false
		}
	}
	return true
}

// Matches reports whether a tool name matches. A nil Matcher matches every call, the
// same as an empty pattern, so a zero value is never a silent match-nothing.
func (m *Matcher) Matches(tool string) bool {
	if m == nil || m.kind == matchEveryCall {
		return true
	}
	if m.kind == matchExact {
		_, ok := m.names[tool]
		return ok
	}
	return m.re.MatchString(tool)
}

// matcherKey is one client's event.
type matcherKey struct{ client, event string }

// MatcherSet is a compiled set of matchers keyed by client and event, immutable after
// CompileMatcherSet. Several entries may target the same event; they are OR'd, the way
// a client's hooks.json may hold several matcher groups for one event.
type MatcherSet struct {
	byEvent map[matcherKey][]*Matcher
	entries int
}

// Len is the number of configured entries (not the number of distinct events).
func (s *MatcherSet) Len() int {
	if s == nil {
		return 0
	}
	return s.entries
}

// Matches reports whether (client, event) acts on tool. An event with no configured
// matcher matches every call, which is the daemon's behaviour before WS-N16; a set with
// no entries at all is the zero value and also matches everything.
func (s *MatcherSet) Matches(client, event, tool string) bool {
	if s == nil || len(s.byEvent) == 0 {
		return true
	}
	matchers := s.byEvent[matcherKey{client, event}]
	if len(matchers) == 0 {
		return true
	}
	for _, m := range matchers {
		if m.Matches(tool) {
			return true
		}
	}
	return false
}

// matcherToolEvents are the events whose bodies carry tool_name (Input.ToolName). A
// matcher on any other event could only ever filter on an empty name, so it is a
// configuration error rather than a silent no-op.
var matcherToolEvents = map[string]bool{
	"PreToolUse":         true,
	"PostToolUse":        true,
	"PostToolUseFailure": true,
}

// matcherEntry is one configured matcher, in the shape MatcherEnv takes.
type matcherEntry struct {
	Client  string `json:"client"`
	Event   string `json:"event"`
	Matcher string `json:"matcher"`
}

// CompileMatcherSet parses XMUSTARD_HOOK_MATCHERS and compiles every pattern once.
// An empty or blank value is an empty set (every event matches), not an error.
func CompileMatcherSet(spec string) (*MatcherSet, error) {
	set := &MatcherSet{byEvent: map[matcherKey][]*Matcher{}}
	if strings.TrimSpace(spec) == "" {
		return set, nil
	}
	dec := json.NewDecoder(strings.NewReader(spec))
	dec.DisallowUnknownFields()
	var entries []matcherEntry
	if err := dec.Decode(&entries); err != nil {
		return nil, fmt.Errorf("%s must be a JSON array of {client,event,matcher} objects: %v", MatcherEnv, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("%s must hold exactly one JSON array", MatcherEnv)
	}
	if len(entries) > MaxMatcherEntries {
		return nil, fmt.Errorf("%s holds %d entries; the limit is %d", MatcherEnv, len(entries), MaxMatcherEntries)
	}
	for i, e := range entries {
		key, ev, err := resolveMatcherTarget(e.Client, e.Event)
		if err != nil {
			return nil, fmt.Errorf("%s: entry %d: %v", MatcherEnv, i, err)
		}
		if !matcherToolEvents[ev.Key()] {
			return nil, fmt.Errorf("%s: entry %d: %s's %s carries no tool_name, so a matcher cannot apply",
				MatcherEnv, i, key.client, ev.Name)
		}
		m, err := CompileMatcher(e.Matcher)
		if err != nil {
			return nil, fmt.Errorf("%s: entry %d (%s:%s): %v", MatcherEnv, i, key.client, ev.Name, err)
		}
		set.byEvent[key] = append(set.byEvent[key], m)
		set.entries++
	}
	return set, nil
}

// resolveMatcherTarget maps a configured client and event (either the client's own
// name or the shared handler's) to the routed client and event.
func resolveMatcherTarget(client, event string) (matcherKey, Event, error) {
	client = strings.TrimSpace(client)
	event = strings.TrimSpace(event)
	var names []string
	for _, c := range Clients {
		names = append(names, c.Name)
		if c.Name != client {
			continue
		}
		if event == "" {
			return matcherKey{}, Event{}, fmt.Errorf("no event named")
		}
		var routed []string
		for _, ev := range c.Events {
			routed = append(routed, ev.Name)
			if ev.Name == event || ev.Key() == event {
				return matcherKey{client: c.Name, event: ev.Name}, ev, nil
			}
		}
		return matcherKey{}, Event{}, fmt.Errorf("%s routes no event %q; its events are %s",
			c.Name, event, strings.Join(routed, ", "))
	}
	return matcherKey{}, Event{}, fmt.Errorf("unknown client %q; clients are %s", client, strings.Join(names, ", "))
}
