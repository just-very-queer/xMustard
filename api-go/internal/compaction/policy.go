package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"xmustard/api-go/internal/evidence"
)

// Per-adapter compaction policy (WS-N15, OQ-N15 default).
//
// Every context-carrying adapter must declare one of exactly two things before this
// package will compact anything for it: a condenser (a message Format the package can
// read and rewrite), or an explicit no-compaction statement that says why and what the
// client does instead. There is no unset state. Register refuses a zero policy, a
// compacting declaration whose format this package does not implement, a declaration
// that is both, and a no-compaction declaration with no reason; NewCondenser refuses a
// client with no policy at all. A newly registered adapter therefore cannot compile
// into a path that silently returns history untouched, and nothing here is match-all:
// an unknown client is an error, not the identity pass.
//
// The shipped table covers every adapter in evidence.clientPolicies; the tests hold
// the two tables together, and package init runs every shipped entry through Register,
// so a broken declaration fails at start-up rather than at the first capture.
//
// The gateway (HAR-09, an opt-in Messages pass-through) is not built in this tree, so
// no daemon path compacts history at run time yet; the one daemon import is the startup
// declaration check (`compaction.RequireAdapters` in cmd/xmustard-api/main.go).
// NewCondenser is the seam the gateway is meant to call: it is the only client-keyed
// entry point, it refuses a no-compaction adapter instead of passing the history through
// unchanged, and a pass it runs retains every replaced original before rewriting
// anything.

var (
	// ErrNoCompaction is returned when the adapter explicitly declares that it has no
	// compaction support.
	ErrNoCompaction = errors.New("compaction: the adapter declares no compaction support")
	// ErrUnknownAdapter is returned when nothing declares a policy for the adapter.
	ErrUnknownAdapter = errors.New("compaction: no compaction policy is declared for the adapter")
)

// Policy is one adapter's compaction declaration: either a condenser (Format names a
// key of Formats) or an explicit no-compaction statement (NoCompaction and Reason).
// A zero Policy is neither and is refused.
type Policy struct {
	// Client is the adapter name (an evidence client name or alias).
	Client string `json:"client"`
	// Format is the wire format the condenser reads. Empty on a no-compaction adapter.
	Format string `json:"format,omitempty"`
	// NoCompaction states explicitly that this adapter has no condenser here.
	NoCompaction bool `json:"no_compaction,omitempty"`
	// Reason explains a no-compaction adapter: what the client does instead.
	Reason string `json:"reason,omitempty"`
}

// Compacts reports whether the policy declares a condenser.
func (p Policy) Compacts() bool { return p.Format != "" }

// validate canonicalises the adapter name and refuses a declaration that would not
// mean something real.
func (p Policy) validate() (Policy, error) {
	name := canonicalClient(p.Client)
	if name == "" {
		return Policy{}, errors.New("compaction: a policy names no client")
	}
	p.Client = name
	p.Format = strings.TrimSpace(p.Format)
	p.Reason = strings.TrimSpace(p.Reason)
	switch {
	case p.Format == "" && !p.NoCompaction:
		return Policy{}, fmt.Errorf("compaction: adapter %q declares neither a condenser nor no-compaction support", name)
	case p.Format != "" && p.NoCompaction:
		return Policy{}, fmt.Errorf("compaction: adapter %q declares both condenser %q and no-compaction support", name, p.Format)
	case p.NoCompaction && p.Reason == "":
		return Policy{}, fmt.Errorf("compaction: adapter %q declares no compaction without a reason", name)
	}
	if p.Format != "" {
		if _, ok := Formats[p.Format]; !ok {
			return Policy{}, fmt.Errorf("compaction: adapter %q declares format %q, which this package does not implement", name, p.Format)
		}
	}
	return p, nil
}

// canonicalClient resolves an evidence client name or alias (claude-code) to its
// client; an unknown name is kept as given so a new adapter can be registered before
// the evidence table learns it.
func canonicalClient(client string) string {
	name := strings.ToLower(strings.TrimSpace(client))
	if name == "" {
		return ""
	}
	if p, ok := evidence.LookupClient(name); ok {
		return p.Client
	}
	return name
}

// policies is the declared table, by canonical client name.
var policies = map[string]Policy{}

// shippedPolicies is the table this package declares for the adapters in
// evidence.clientPolicies. Claude Code and Pi have a condenser; every other adapter
// says explicitly that it has none and what it does instead.
var shippedPolicies = []Policy{
	{Client: "claude", Format: "anthropic"},
	{Client: "pi", Format: "pi"},
	{Client: "codex", NoCompaction: true,
		Reason: "Codex's PostToolUse replaces a tool result's output (decision=block) and its hooks expose no history seam; compaction stays with Codex"},
	{Client: "cursor", NoCompaction: true,
		Reason: "Cursor's postToolUse replaces MCP results only and its hooks expose no history seam; compaction stays with Cursor"},
	{Client: "opencode", NoCompaction: true,
		Reason: "the OpenCode plugin masks older tool results in its session context hook; this package is not wired into that path, so the Go library compacts nothing for OpenCode"},
	{Client: "letta", NoCompaction: true,
		Reason: "Letta reaches xMustard through MCP calls in Bash and has no history seam; compaction stays with Letta"},
	{Client: "mcp", NoCompaction: true,
		Reason: "an MCP client calls tools and carries no message array this package can read"},
	{Client: "http", NoCompaction: true,
		Reason: "the HTTP evidence envelope carries no conversation history"},
}

func init() {
	for _, p := range shippedPolicies {
		if err := Register(p); err != nil {
			panic("compaction: shipped policy: " + err.Error())
		}
	}
}

// Register declares p for its adapter. It is the registration-time constructor: a
// compacting path must name a format this package implements, a no-compaction path
// must say why, and a client whose policy is already declared is refused rather than
// silently replaced. A caller that registers a new adapter gets the fail-closed
// behaviour the row asks for without changing any existing adapter's declaration.
func Register(p Policy) error {
	valid, err := p.validate()
	if err != nil {
		return err
	}
	if existing, ok := policies[valid.Client]; ok {
		return fmt.Errorf("compaction: adapter %q already declares a policy (%+v)", valid.Client, existing)
	}
	policies[valid.Client] = valid
	return nil
}

// LookupPolicy returns the declared policy of a client name or alias.
func LookupPolicy(client string) (Policy, bool) {
	p, ok := policies[canonicalClient(client)]
	return p, ok
}

// Policies lists the declared policies sorted by client.
func Policies() []Policy {
	out := make([]Policy, 0, len(policies))
	for _, p := range policies {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Client < out[j].Client })
	return out
}

// RequireAdapters returns an error naming every adapter in names (client names or
// aliases) that declares no policy. The daemon's startup interlock calls it with every
// adapter that carries a client's conversation, so a newly added adapter with no
// declaration fails startup instead of serving a path that silently leaves history
// uncompacted. Duplicate names are fine.
func RequireAdapters(names []string) error {
	var missing []string
	seen := map[string]bool{}
	for _, name := range names {
		canonical := canonicalClient(name)
		if canonical == "" || seen[canonical] {
			continue
		}
		seen[canonical] = true
		if _, ok := policies[canonical]; !ok {
			missing = append(missing, canonical)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf("compaction: no compaction policy is declared for adapter(s) %s; declare a condenser or an explicit no-compaction reason", strings.Join(missing, ", "))
}

// Condenser is one adapter's real compaction path: its validated policy resolved to
// the message format it declared, plus the pass options.
type Condenser struct {
	Client  string
	Format  Format
	Options Options
}

// NewCondenser resolves client's declared policy to its condenser. It refuses
// ErrUnknownAdapter when nothing declares the client and ErrNoCompaction when the
// client declared that it has no compaction support, so a compacting caller cannot
// mistake an untouched history for a compacted one. This is the HAR-09 gateway's entry
// point.
func NewCondenser(client string, opts Options) (*Condenser, error) {
	p, ok := LookupPolicy(client)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAdapter, strings.TrimSpace(client))
	}
	if !p.Compacts() {
		return nil, fmt.Errorf("%w: %q (%s)", ErrNoCompaction, p.Client, p.Reason)
	}
	return &Condenser{Client: p.Client, Format: Formats[p.Format], Options: opts}, nil
}

// Compact runs one pass over msgs through the condenser, retaining every replaced
// original before anything is rewritten.
func (c *Condenser) Compact(ctx context.Context, msgs []json.RawMessage, r Retainer) (Result, error) {
	if c == nil || c.Format == nil {
		return Result{}, ErrNoCompaction
	}
	return Compact(ctx, c.Format, msgs, r, c.Options)
}
