package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"xmustard/api-go/internal/evidence"
)

// Every adapter in the evidence client table declares a compaction policy, and the
// declaration is about the same client (an alias resolves to its canonical name).
func TestEveryEvidenceAdapterDeclaresACompactionPolicy(t *testing.T) {
	for _, name := range evidence.ClientNames() {
		want, _ := evidence.LookupClient(name)
		p, ok := LookupPolicy(name)
		if !ok {
			t.Errorf("evidence client %q has no compaction policy", name)
			continue
		}
		if p.Client != want.Client {
			t.Errorf("%q declares %q, evidence says %q", name, p.Client, want.Client)
		}
		if p.Compacts() == p.NoCompaction {
			t.Errorf("%s must declare exactly one of condenser or no compaction: %+v", p.Client, p)
		}
	}
	// and nothing is declared for an adapter the evidence table does not have
	evidenceNames := map[string]bool{}
	for _, name := range evidence.ClientNames() {
		evidenceNames[name] = true
	}
	for _, p := range Policies() {
		if !evidenceNames[p.Client] {
			t.Errorf("policy for unknown client %q", p.Client)
		}
	}
}

// The declaration table states the shipped behaviour: the two formats this package
// implements have a condenser, and every other adapter says explicitly that it has
// none and why.
func TestShippedPoliciesNameTheFormatOrSayWhyNot(t *testing.T) {
	for _, c := range []struct{ client, format string }{{"claude", "anthropic"}, {"pi", "pi"}} {
		p, ok := LookupPolicy(c.client)
		if !ok || !p.Compacts() || p.Format != c.format || p.NoCompaction {
			t.Errorf("%s: %+v %v", c.client, p, ok)
		}
	}
	for _, client := range []string{"codex", "cursor", "opencode", "letta", "mcp", "http"} {
		p, ok := LookupPolicy(client)
		if !ok || p.Compacts() || !p.NoCompaction || strings.TrimSpace(p.Reason) == "" {
			t.Errorf("%s must be an explicit no-compaction adapter: %+v %v", client, p, ok)
		}
	}
}

// The constructor rejects a missing policy and a declared no-compaction adapter rather
// than handing back an identity pass the caller could mistake for a compaction.
func TestNewCondenserRejectsMissingPolicyAndNoCompaction(t *testing.T) {
	if _, err := NewCondenser("netscape", Options{}); !errors.Is(err, ErrUnknownAdapter) {
		t.Fatalf("missing policy: %v", err)
	}
	if _, err := NewCondenser("", Options{}); !errors.Is(err, ErrUnknownAdapter) {
		t.Fatalf("empty client: %v", err)
	}
	for _, client := range []string{"codex", "cursor", "opencode", "letta"} {
		if c, err := NewCondenser(client, Options{}); !errors.Is(err, ErrNoCompaction) || c != nil {
			t.Fatalf("%s: %+v %v", client, c, err)
		}
	}
	// an alias resolves to the client's own condenser
	c, err := NewCondenser("claude-code", Options{})
	if err != nil || c == nil || c.Client != "claude" || c.Format != Formats["anthropic"] {
		t.Fatalf("claude-code: %+v %v", c, err)
	}
	// a nil condenser is refused too, never a silent pass
	if _, err := (*Condenser)(nil).Compact(context.Background(), nil, nil); !errors.Is(err, ErrNoCompaction) {
		t.Fatalf("nil condenser: %v", err)
	}
}

// Register is the registering constructor: it refuses every incomplete or contradictory
// declaration, and accepts a new adapter's real condenser exactly once.
func TestRegisterRejectsIncompleteOrContradictoryPolicies(t *testing.T) {
	for _, c := range []struct {
		name string
		p    Policy
		want string
	}{
		{"no client", Policy{Format: "anthropic"}, "names no client"},
		{"neither", Policy{Client: "n15-test-neither"}, "declares neither"},
		{"both", Policy{Client: "n15-test-both", Format: "anthropic", NoCompaction: true, Reason: "x"}, "declares both"},
		{"no reason", Policy{Client: "n15-test-no-reason", NoCompaction: true}, "without a reason"},
		{"unknown format", Policy{Client: "n15-test-format", Format: "gemini"}, "does not implement"},
		{"already declared", Policy{Client: "claude", Format: "anthropic"}, "already declares"},
	} {
		if err := Register(c.p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// a new adapter with a real condenser and a new no-compaction adapter register
	// additively, and resolve through NewCondenser; the test removes them again so the
	// shipped table is what the rest of the package sees.
	newCondenser := Policy{Client: "N15-Test-Condenser", Format: "anthropic"}
	newNone := Policy{Client: "n15-test-none", NoCompaction: true, Reason: "test adapter has no history seam"}
	if err := Register(newCondenser); err != nil {
		t.Fatal(err)
	}
	if err := Register(newNone); err != nil {
		t.Fatal(err)
	}
	defer delete(policies, "n15-test-condenser")
	defer delete(policies, "n15-test-none")
	if p, ok := LookupPolicy("n15-test-condenser"); !ok || p.Client != "n15-test-condenser" || p.Format != "anthropic" {
		t.Fatalf("registered condenser: %+v %v", p, ok)
	}
	if _, err := NewCondenser("n15-test-condenser", Options{}); err != nil {
		t.Fatalf("registered condenser must resolve: %v", err)
	}
	if _, err := NewCondenser("n15-test-none", Options{}); !errors.Is(err, ErrNoCompaction) {
		t.Fatalf("registered no-compaction adapter: %v", err)
	}
	// the second registration of the same adapter is refused, so a policy is never
	// silently replaced under a running caller
	if err := Register(newCondenser); err == nil {
		t.Fatal("a repeated registration must be refused")
	}
}

// TestAdapterMatrixCompactsUnderPressure is the row's table-driven matrix: every
// adapter with a condenser is driven through its declared format with synthetic
// history whose size crosses TriggerBytes, and the pass must return a bounded result
// that keeps its invariants; every no-compaction adapter must refuse rather than pass
// the history through.
func TestAdapterMatrixCompactsUnderPressure(t *testing.T) {
	builders := map[string]func(t *testing.T) []json.RawMessage{
		"claude": func(t *testing.T) []json.RawMessage { return syntheticAnthropic(t) },
		"pi":     func(t *testing.T) []json.RawMessage { return syntheticPi(t) },
	}
	for _, p := range Policies() {
		t.Run(p.Client, func(t *testing.T) {
			if !p.Compacts() {
				c, err := NewCondenser(p.Client, Options{})
				if !errors.Is(err, ErrNoCompaction) || c != nil {
					t.Fatalf("no-compaction adapter %s: %+v %v", p.Client, c, err)
				}
				// and the policy itself records why, not merely that
				if strings.TrimSpace(p.Reason) == "" {
					t.Fatalf("%s has no reason", p.Client)
				}
				return
			}
			build, ok := builders[p.Client]
			if !ok {
				t.Fatalf("compacting adapter %s has no matrix fixture", p.Client)
			}
			in := build(t)
			rt := newMemRetainer()
			c, err := NewCondenser(p.Client, Options{TriggerBytes: 4096, Workspace: "ws"})
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.Compact(context.Background(), in, rt)
			if err != nil {
				t.Fatal(err)
			}
			checkInvariants(t, c.Format, in, res.Messages, res, rt)
			s := res.Stats
			if s.Replaced == 0 || rt.calls != 1 {
				t.Fatalf("%s: nothing compacted under pressure: %+v (%d retentions)", p.Client, s, rt.calls)
			}
			if s.OutputBytes >= s.InputBytes {
				t.Fatalf("%s: the pass did not bound the history: %d -> %d bytes", p.Client, s.InputBytes, s.OutputBytes)
			}
			// bounded: every kept result is either whole or a stub under 1 KiB, so the
			// output cannot keep the replaced bytes.
			if s.OutputBytes > s.InputBytes/2 {
				t.Fatalf("%s: expected the synthetic history to shrink well past half: %+v", p.Client, s)
			}
			// and a second pass over the compacted history changes nothing and retains
			// nothing (the matrix proves the result is stable, not merely small)
			again := newMemRetainer()
			second, err := c.Compact(context.Background(), res.Messages, again)
			if err != nil {
				t.Fatal(err)
			}
			if second.Stats.Replaced != 0 || again.calls != 0 {
				t.Fatalf("%s: a compacted history compacted again: %+v (%d retentions)", p.Client, second.Stats, again.calls)
			}
			for i := range res.Messages {
				if string(res.Messages[i]) != string(second.Messages[i]) {
					t.Fatalf("%s: message %d changed on the second pass", p.Client, i)
				}
			}
		})
	}
	// the matrix covered every compacting adapter and exercised both formats
	covered := map[string]bool{}
	for _, p := range Policies() {
		if p.Compacts() {
			covered[p.Format] = true
		}
	}
	for format := range Formats {
		if !covered[format] {
			t.Fatalf("format %q has no adapter in the matrix", format)
		}
	}
}

// TestPolicyMatrixBelowTriggerIsANoOp pins the other side of the threshold: below
// TriggerBytes the condenser returns the input unchanged and retains nothing.
func TestPolicyMatrixBelowTriggerIsANoOp(t *testing.T) {
	for _, client := range []string{"claude", "pi"} {
		in := syntheticAnthropic(t)
		if client == "pi" {
			in = syntheticPi(t)
		}
		c, err := NewCondenser(client, Options{TriggerBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		rt := newMemRetainer()
		res, err := c.Compact(context.Background(), in, rt)
		if err != nil || res.Stats.Replaced != 0 || rt.calls != 0 {
			t.Fatalf("%s: %+v %v (%d retentions)", client, res.Stats, err, rt.calls)
		}
		for i := range in {
			if string(in[i]) != string(res.Messages[i]) {
				t.Fatalf("%s: message %d changed below the trigger", client, i)
			}
		}
	}
}

// syntheticAnthropic is a ten-exchange Anthropic history whose results push the
// conversation past TriggerBytes: the first seven exchanges are old enough to compact,
// the last three stay whole.
func syntheticAnthropic(t *testing.T) []json.RawMessage {
	t.Helper()
	var msgs []map[string]any
	msgs = append(msgs, user(text("Synthetic pressure: fix the reducer.")))
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("toolu_matrix_%02d", i)
		msgs = append(msgs,
			assistant(toolUse(id, "Bash", map[string]any{"command": fmt.Sprintf("go test ./pkg%d", i)})),
			user(toolResult(id, syntheticOutput(i), i == 0)))
	}
	return anthropicSession(t, msgs...)
}

// syntheticPi is the same history in Pi's AgentMessage format.
func syntheticPi(t *testing.T) []json.RawMessage {
	t.Helper()
	var msgs []map[string]any
	msgs = append(msgs, map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": "Synthetic pressure: fix the reducer."}}})
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("call_matrix_%02d", i)
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": []map[string]any{
				{"type": "toolCall", "id": id, "name": "bash", "arguments": map[string]any{"command": fmt.Sprintf("go test ./pkg%d", i)}},
			}},
			map[string]any{"role": "toolResult", "toolCallId": id, "toolName": "bash", "isError": i == 0,
				"content": []map[string]any{{"type": "text", "text": syntheticOutput(i)}}})
	}
	out := make([]json.RawMessage, len(msgs))
	for i, m := range msgs {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = b
	}
	return out
}

// syntheticOutput is a tool result larger than MinResultBytes, distinct per exchange so
// each stub is shorter than what it replaces and nothing is mistaken for a repeat.
func syntheticOutput(i int) string {
	return fmt.Sprintf("=== RUN   TestReducer%02d\n", i) +
		strings.Repeat(fmt.Sprintf("pkg%d line of synthetic tool output the model already read\n", i), 64) +
		"\n--- FAIL: TestReducer (0.00s)\n    reducers_test.go:212: synthetic failure\n"
}
