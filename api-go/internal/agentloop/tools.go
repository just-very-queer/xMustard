package agentloop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"xmustard/api-go/internal/modelrelay"
)

type role string

const roleOrchestrator role = "orchestrator"

func schema(s string) json.RawMessage { return json.RawMessage(s) }

// localTools keeps a fixed order: the tool table is part of the cached request prefix.
var localTools = []modelrelay.Tool{
	{Name: "read", Description: "Read a text file, up to 32 KiB. offset is the first line (from 1), limit the number of lines.",
		Parameters: schema(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer","minimum":1},"limit":{"type":"integer","minimum":1}},"required":["path"],"additionalProperties":false}`)},
	{Name: "list", Description: "List one directory. Directories end in /, links in @.",
		Parameters: schema(`{"type":"object","properties":{"path":{"type":"string","description":"default: the workspace root"}},"additionalProperties":false}`)},
	{Name: "edit", Description: "Replace old_string, which must occur exactly once in the file, by new_string. An empty old_string creates a new file.",
		Parameters: schema(`{"type":"object","properties":{"path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"}},"required":["path","old_string","new_string"],"additionalProperties":false}`)},
	{Name: "bash", Description: "Run a bash command in the workspace root and return its output and exit status. Pushing, merging and branch-protection changes are refused.",
		Parameters: schema(`{"type":"object","properties":{"command":{"type":"string"},"timeout_seconds":{"type":"integer","minimum":1,"maximum":600,"description":"default 120"}},"required":["command"],"additionalProperties":false}`)},
}

var localNames = set("read", "list", "edit", "bash", "task")
var writesLocally = set("edit", "bash")

func (a *agent) call(ctx context.Context, c modelrelay.ToolCall) (string, bool) {
	if !a.allowed[c.Name] {
		var names []string
		for _, t := range a.tools {
			names = append(names, t.Name)
		}
		return fmt.Sprintf("there is no tool %.64q here; the tools are %s", c.Name, strings.Join(names, ", ")), false
	}
	raw := []byte(strings.TrimSpace(c.Arguments))
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	// Invalid UTF-8 would become U+FFFD in the decoder and end up in a file.
	if !utf8.Valid(raw) || raw[0] != '{' || !json.Valid(raw) {
		return "the arguments are not a JSON object; send the call again", false
	}
	if c.Name == taskTool.Name {
		return a.delegate(ctx, raw)
	}
	if !localNames[c.Name] {
		out, isErr, err := a.cfg.Server.Call(ctx, c.Name, raw)
		if err != nil {
			return err.Error(), false
		}
		return out, !isErr
	}
	var in struct {
		Path    string `json:"path"`
		Offset  int    `json:"offset"`
		Limit   int    `json:"limit"`
		Old     string `json:"old_string"`
		New     string `json:"new_string"`
		Command string `json:"command"`
		Timeout int    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "the arguments do not fit the tool: " + err.Error(), false
	}
	var out string
	var err error
	switch c.Name {
	case "read":
		out, err = a.ws.read(in.Path, in.Offset, in.Limit)
	case "list":
		out, err = a.ws.list(in.Path)
	case "edit":
		var rel string
		if rel, err = a.ws.edit(in.Path, in.Old, in.New, a.scope); err == nil {
			out = "edited " + rel
			a.noteChanged(rel)
		}
	case "bash":
		return runBash(ctx, a.ws.dir, in.Command, time.Duration(min(max(in.Timeout, 0), 3600))*time.Second)
	}
	if err != nil {
		return c.Name + ": " + err.Error(), false
	}
	return out, true
}

func (a *agent) noteChanged(paths ...string) {
	for _, p := range paths {
		seen := false
		for _, q := range a.changed {
			seen = seen || p == q
		}
		if !seen && len(a.changed) < 200 {
			a.changed = append(a.changed, p)
		}
	}
}
