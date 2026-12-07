package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"xmustard/api-go/internal/groundbudget"
)

// Built-in documentation resources. tools/list advertises a lean schema (a tested
// byte cap per protocol version and role); what it leaves out, the arguments tools/call
// also accepts and the output-budget contract of ground, is disclosed here on demand.
// The text is generated from the tool table and the ground section table, so it cannot
// drift from what the server validates and the API does.

// DocsURI documents the arguments tools/list does not advertise.
const DocsURI = groundbudget.DocsURI

const docsScheme = "xmustard://docs/"

var (
	toolsDocOnce sync.Once
	toolsDocText string
)

func toolsDoc() string {
	toolsDocOnce.Do(func() { toolsDocText = renderToolsDoc(Tools()) })
	return toolsDocText
}

func renderToolsDoc(tools []*Tool) string {
	var b strings.Builder
	b.WriteString("# xMustard tool arguments not listed in tools/list\n\n")
	b.WriteString("tools/list advertises a lean schema so every session's prompt prefix stays small; its size is capped by a " +
		"test per protocol version and role. tools/call also accepts the arguments below, validated exactly like listed " +
		"ones: unknown names, wrong types and out-of-range values are rejected, never clamped, with a tool error " +
		"(isError) that says what was wrong and lists the tool's arguments. A client that validates " +
		"calls against the closed inputSchema before sending them can start the MCP server with XMUSTARD_MCP_SCHEMA=full " +
		"to list them.\n")
	for _, t := range tools {
		if len(t.Advanced) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n## %s\n\n", t.Name)
		for _, a := range t.Advanced {
			fmt.Fprintf(&b, "- `%s` (%s)", a.Name, argShape(a))
			if a.Desc != "" {
				b.WriteString(": " + a.Desc)
			}
			b.WriteString("\n")
		}
		if t.Doc != "" {
			b.WriteString("\n" + strings.TrimSuffix(t.Doc, "\n") + "\n")
		}
	}
	b.WriteString("\n## Human approvers\n\nA remember or verify call made with a human approver's token (kind human, " +
		"human-approver role) is held until the human confirms it. When the client declared the elicitation capability " +
		"(protocol 2025-06-18) the server shows the write with elicitation/create (its op or outcome, ids, revision and " +
		"quoted text) and records it only on an explicit accept with confirm=true, and only while the write still matches " +
		"what was shown; otherwise nothing is recorded, and the human can act from a terminal with `xmustard-ops " +
		"approve|reject|queue`. Such a record is labelled advisory: the client configuration holding the token is " +
		"readable by agent processes. A presence-only token is refused here. Merge approvals are never made over MCP " +
		"(`xmustard-ops review approve|revoke|gate`).\n")
	b.WriteString("\n## Hidden aliases\n\nAccepted on tools/call and never listed; each folds onto its canonical argument " +
		"and the call's _meta[\"xmustard/normalized\"] records it. Claude Code drops an argument named exactly `query`, " +
		"so the listed name is `q`.\n\n")
	for _, t := range tools {
		names := make([]string, 0, len(t.Aliases))
		for alias := range t.Aliases {
			names = append(names, alias)
		}
		sort.Strings(names)
		for _, alias := range names {
			fmt.Fprintf(&b, "- %s: `%s` for `%s`\n", t.Name, alias, t.Aliases[alias])
		}
	}
	return b.String()
}

// argShape renders an argument's type and bounds for the documentation.
func argShape(a Arg) string {
	shape := a.Type
	if a.List {
		shape = "comma-separated string or array of strings"
	}
	if a.Type == typeInteger || a.Type == typeNumber {
		shape += fmt.Sprintf(", %d to %d", a.Min, a.Max)
	}
	if len(a.Enum) > 0 {
		each := "one of"
		if a.List {
			each = "each one of"
		}
		shape += "; " + each + ": " + strings.Join(a.Enum, ", ")
	}
	return shape
}

// MemoryIndexURI is the promoted-title index of the session's workspace (PAR-RCL-05):
// the instructions point to it, since they are static and cannot carry the titles.
const MemoryIndexURI = "xmustard://memory/index"

func docsList() []map[string]any {
	return []map[string]any{{
		"uri": DocsURI, "name": "xMustard tool arguments not in tools/list", "mimeType": "text/markdown",
		"description": "Arguments tools/call accepts beyond the listed schema, the output-budget contracts of ground, search, explain and impact, search mode=symbol, the history and task modes, explain's outline and symbol context, and hidden aliases.",
	}, {
		"uri": MemoryCoreURI, "name": "xMustard standing memory", "mimeType": "application/json",
		"description": "The standing-memory projection of the session's workspace: the human-approved core tier, each entry " +
			"pinned to its approved revision, and the deferred index of titles, stamped with the memory revision (text holds " +
			"what initialize.instructions carries).",
	}, {
		"uri": MemoryIndexURI, "name": "xMustard promoted memory titles", "mimeType": "application/json",
		"description": "recall(names_only=true) over promoted memory of the session's workspace: id, title, topic, state, stale and paths, " +
			"best first; next_cursor continues it through recall. Fetch an entry with recall(entry_id).",
	}}
}

// memoryIndex reads the promoted-title index: recall with names_only at the largest
// page and output budget, for the workspace a tool call naming none would use. The
// API applies the caller's role gates as for the tool, and the connection's read-only
// mode applies here too: the read goes out through serveResourceTool, not RunTool. A
// read-only refusal is returned to the client as the tool result it is, the same
// refusal a named recall gets, and is not rewrapped as a JSON-RPC error.
func (s *Session) memoryIndex(ctx context.Context) (any, *RPCError) {
	res, rerr := s.serveResourceTool(ctx, recallTool, map[string]string{
		"names_only": "true", "limit": strconv.Itoa(maxRecallLimit), "max_chars": strconv.Itoa(recallMaxMaxChars),
	})
	if rerr != nil {
		return nil, rerr
	}
	if isErr, _ := res["isError"].(bool); isErr {
		// a read-only refusal is a tool result the client can act on; a refused API
		// call is a protocol error. The two are told apart by the gate's own marker.
		if meta, _ := res["_meta"].(map[string]any); meta[readOnlyRefusalMeta] == true {
			return res, nil
		}
		return nil, &RPCError{Code: CodeInternal, Message: refusalMessage(res), Data: map[string]any{"uri": MemoryIndexURI}}
	}
	var text string
	if content, _ := res["content"].([]map[string]any); len(content) > 0 {
		text, _ = content[0]["text"].(string)
	}
	return map[string]any{"contents": []map[string]any{{"uri": MemoryIndexURI, "mimeType": "application/json", "text": text}},
		"_meta": res["_meta"]}, nil
}

// resourcesList lists the docs resources, then the provider's.
func (s *Session) resourcesList(ctx context.Context) any {
	docs := docsList()
	r := s.srv.opts.Resources
	if r == nil {
		return map[string]any{"resources": docs}
	}
	res := r.List(ctx)
	m, ok := res.(map[string]any)
	if !ok {
		return res
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	list, _ := m["resources"].([]map[string]any)
	out["resources"] = append(docs, list...)
	return out
}

// readResource serves a docs URI itself and hands every other URI to the provider.
func (s *Session) readResource(ctx context.Context, params json.RawMessage) (any, *RPCError) {
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.URI == "" {
		return nil, &RPCError{Code: CodeInvalidParams, Message: "invalid params: uri is required"}
	}
	if strings.HasPrefix(p.URI, docsScheme) {
		if p.URI != DocsURI {
			return nil, &RPCError{Code: CodeResourceNotFound, Message: "resource not found: " + p.URI,
				Data: map[string]any{"uri": p.URI, "reason": "unknown_doc", "available": []string{DocsURI}}}
		}
		return map[string]any{"contents": []map[string]any{{"uri": DocsURI, "mimeType": "text/markdown", "text": toolsDoc()}}}, nil
	}
	if p.URI == MemoryIndexURI {
		return s.memoryIndex(ctx)
	}
	if p.URI == MemoryCoreURI {
		return s.memoryCore(ctx)
	}
	if r := s.srv.opts.Resources; r != nil {
		return r.Read(ctx, params)
	}
	return nil, &RPCError{Code: CodeResourceNotFound, Message: "resource not found: " + p.URI,
		Data: map[string]any{"uri": p.URI, "reason": "unknown_scheme"}}
}
