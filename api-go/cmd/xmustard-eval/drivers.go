package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Drivers launch one headless client per run and parse its event stream:
//
//	claude  claude -p --output-format stream-json; final event {"type":"result"}
//	codex   codex exec --json; final events {"type":"turn.completed"|"turn.failed"}
//	pi      pi --mode rpc; the harness sends a prompt, waits for agent_settled, then
//	        asks get_session_stats, whose response is the final accounting event
//	opencode opencode run --standalone --auto --format json; the prompt on stdin, and
//	        each step_finish's tokens and cost sum to the accounting
//
// Token and cost numbers come only from those final events (plus a price table for
// codex, which reports no cost). Nothing is estimated from text length.
var driverNames = []string{"claude", "codex", "pi", "opencode"}

// xmustardTools are the nine agent tools plus the Pi adapter's expansion tool.
var xmustardTools = []string{"ground", "recall", "remember", "verify", "search", "explain", "impact", "diagnostics", "why_failed", "xmustard_expand"}

// Usage is token usage as the client reported it.
type Usage struct {
	Input      int64 `json:"input"` // uncached input tokens
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`
	Reasoning  int64 `json:"reasoning,omitempty"` // subset of Output, where the client reports it
	Total      int64 `json:"total"`
}

// ToolResult is one xMustard (or peer) tool result exactly as the model received it.
type ToolResult struct {
	Tool    string `json:"tool"`
	Text    string `json:"-"`
	Bytes   int    `json:"bytes"`
	IsError bool   `json:"is_error,omitempty"`
}

// Transcript is what the harness extracts from one client event stream.
type Transcript struct {
	FinalEvent bool   `json:"final_event"`
	FinalKind  string `json:"final_kind,omitempty"`
	Usage      Usage  `json:"usage"`
	// UsageReported is set only when the client reported usage for the whole session
	// in its final event. Without it Usage is partial or empty (a run killed before
	// its final event, a codex turn.failed) and the report leaves the run out of
	// every token number instead of counting it as 0.
	UsageReported bool           `json:"usage_reported"`
	UsageSource   string         `json:"usage_source,omitempty"`
	CostUSD       *float64       `json:"cost_usd,omitempty"`
	CostSource    string         `json:"cost_source"`
	Model         string         `json:"model,omitempty"`
	NumTurns      int            `json:"num_turns"`
	IsError       bool           `json:"is_error,omitempty"`
	ErrorText     string         `json:"error_text,omitempty"`
	ToolCalls     map[string]int `json:"tool_calls"`
	MCPServers    []string       `json:"mcp_servers,omitempty"`
	XmResults     []ToolResult   `json:"xmustard_results,omitempty"`
	PeerResults   []ToolResult   `json:"peer_results,omitempty"`
	Events        int            `json:"events"`
	UnparsedLines int            `json:"unparsed_lines,omitempty"`
}

// Cost sources.
const (
	CostClientFinal   = "client_final_event"
	CostClientMessage = "client_message_events" // pi without a stats response
	CostPriceTable    = "price_table"
	CostUnpriced      = "unpriced"
)

// DriverRequest is everything a driver needs to build one client invocation.
type DriverRequest struct {
	Arm          Arm
	Model        string
	WorkDir      string
	Servers      []MCPServer       // MCP servers this arm adds (xMustard or a peer)
	PiEnv        map[string]string // Pi adapter environment for xMustard arms
	HookArgs     []string
	Client       ClientConfig
	UserServers  []string // codex: operator-configured MCP servers to disable
	XmServerName string   // MCP server name the xMustard tools are registered under
	// ConfigDir is a private per-run directory for client config files, so server
	// credentials never appear in a command line (other local users can read argv).
	ConfigDir string
	// ExternalSandbox is set when the harness runs the client under sandbox-exec. A
	// macOS seatbelt cannot be applied inside another one (`codex sandbox macos` fails
	// with "sandbox_apply: Operation not permitted" under sandbox-exec), so codex is
	// told the sandbox is external instead of failing every shell command.
	ExternalSandbox bool
}

// Invocation is a concrete client command.
type Invocation struct {
	Bin   string
	Args  []string
	Env   []string // additions to the scrubbed environment
	Stdin string   // one-shot prompt (claude, codex)
}

// Driver builds invocations and parses transcripts for one client.
type Driver interface {
	Build(req DriverRequest, prompt string) (Invocation, error)
	Parse(r io.Reader, xmServer string) Transcript
	// Interactive reports whether the prompt is delivered over an RPC session.
	Interactive() bool
}

func driverByName(name string) (Driver, error) {
	switch name {
	case "claude":
		return claudeDriver{}, nil
	case "codex":
		return codexDriver{}, nil
	case "pi":
		return piDriver{}, nil
	case "opencode":
		return opencodeDriver{}, nil
	}
	return nil, fmt.Errorf("unknown driver %q (want one of %v)", name, driverNames)
}

func binOr(c ClientConfig, def string) string {
	if c.Bin != "" {
		return c.Bin
	}
	return def
}

// defaultBin is the client binary a driver runs when clients.<driver>.bin is unset.
// Build and the manifest's version probe (runner.go clientVersion) both read it, so the
// recorded version names the binary that actually ran.
func defaultBin(driver string) string {
	if driver == "opencode" {
		return "opencode2" // the 2.x CLI; `opencode` is the 1.x binary
	}
	return driver
}

// ---- claude ----

type claudeDriver struct{}

func (claudeDriver) Interactive() bool { return false }

func (claudeDriver) Build(req DriverRequest, prompt string) (Invocation, error) {
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--no-session-persistence",
		"--permission-mode", "bypassPermissions"}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.Client.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(req.Client.MaxBudgetUSD, 'f', -1, 64))
	}
	if req.Arm.IsolateMCP {
		servers := map[string]any{}
		for _, s := range req.Servers {
			servers[s.Name] = map[string]any{"type": "stdio", "command": s.Command, "args": nonNil(s.Args), "env": nonNilMap(s.Env)}
		}
		cfg, err := json.Marshal(map[string]any{"mcpServers": servers})
		if err != nil {
			return Invocation{}, err
		}
		path := filepath.Join(req.ConfigDir, "mcp.json")
		if err := os.WriteFile(path, cfg, 0o600); err != nil {
			return Invocation{}, err
		}
		// --mcp-config is variadic; --strict-mcp-config after it ends the list.
		args = append(args, "--mcp-config", path, "--strict-mcp-config")
	}
	args = append(args, req.HookArgs...)
	args = append(args, req.Client.Args...)
	return Invocation{Bin: binOr(req.Client, "claude"), Args: args, Stdin: prompt}, nil
}

func (claudeDriver) Parse(r io.Reader, xmServer string) Transcript {
	t := Transcript{ToolCalls: map[string]int{}, CostSource: CostUnpriced}
	idName := map[string]string{}
	xmPrefix := "mcp__" + xmServer + "__"
	var fallback Usage
	eachJSONLine(r, &t, func(ev map[string]any) {
		switch str(ev["type"]) {
		case "system":
			if str(ev["subtype"]) == "init" {
				t.Model = str(ev["model"])
				for _, s := range arr(ev["mcp_servers"]) {
					m := obj(s)
					t.MCPServers = append(t.MCPServers, str(m["name"])+":"+str(m["status"]))
				}
			}
		case "assistant":
			for _, b := range arr(obj(ev["message"])["content"]) {
				blk := obj(b)
				if str(blk["type"]) == "tool_use" {
					name := str(blk["name"])
					idName[str(blk["id"])] = name
					t.ToolCalls[name]++
				}
			}
		case "user":
			for _, b := range arr(obj(ev["message"])["content"]) {
				blk := obj(b)
				if str(blk["type"]) != "tool_result" {
					continue
				}
				name := idName[str(blk["tool_use_id"])]
				text := contentText(blk["content"])
				res := ToolResult{Tool: name, Text: text, Bytes: len(text), IsError: boolean(blk["is_error"])}
				switch {
				case xmServer != "" && strings.HasPrefix(name, xmPrefix):
					res.Tool = strings.TrimPrefix(name, xmPrefix)
					t.XmResults = append(t.XmResults, res)
				case strings.HasPrefix(name, "mcp__"):
					t.PeerResults = append(t.PeerResults, res)
				}
			}
		case "result":
			t.FinalEvent, t.FinalKind = true, "result"
			t.IsError = boolean(ev["is_error"]) || str(ev["subtype"]) != "success"
			if t.IsError {
				t.ErrorText = firstNonEmpty(str(ev["result"]), str(ev["subtype"]))
			}
			t.NumTurns = int(num(ev["num_turns"]))
			if c, ok := ev["total_cost_usd"].(float64); ok {
				t.CostUSD, t.CostSource = &c, CostClientFinal
			}
			u := obj(ev["usage"])
			_, hasModelUsage := ev["modelUsage"].(map[string]any)
			t.UsageReported = u != nil || hasModelUsage
			fallback = Usage{
				Input:      int64(num(u["input_tokens"])),
				CacheWrite: int64(num(u["cache_creation_input_tokens"])),
				CacheRead:  int64(num(u["cache_read_input_tokens"])),
				Output:     int64(num(u["output_tokens"])),
			}
			// modelUsage covers every model the session billed (the cost figure does
			// too), so it is preferred over the main-model usage block when present.
			var mu Usage
			mm := obj(ev["modelUsage"])
			for _, k := range sortedKeys(mm) {
				m := obj(mm[k])
				mu.Input += int64(num(m["inputTokens"]))
				mu.Output += int64(num(m["outputTokens"]))
				mu.CacheRead += int64(num(m["cacheReadInputTokens"]))
				mu.CacheWrite += int64(num(m["cacheCreationInputTokens"]))
			}
			if len(mm) > 0 {
				t.Usage, t.UsageSource = mu, "result.modelUsage"
			} else {
				t.Usage, t.UsageSource = fallback, "result.usage"
			}
		}
	})
	t.Usage.Total = t.Usage.Input + t.Usage.CacheRead + t.Usage.CacheWrite + t.Usage.Output
	return t
}

// ---- codex ----

type codexDriver struct{}

func (codexDriver) Interactive() bool { return false }

func (codexDriver) Build(req DriverRequest, prompt string) (Invocation, error) {
	sandbox := "workspace-write"
	if req.ExternalSandbox {
		sandbox = "danger-full-access"
	}
	// --ephemeral: no session files, which later runs of any arm could read
	args := []string{"exec", "--ephemeral", "--json", "--color", "never", "-C", req.WorkDir, "--sandbox", sandbox}
	if req.Model != "" {
		args = append(args, "-m", req.Model)
	}
	if req.Arm.IsolateMCP {
		// `-c mcp_servers={}` merges instead of replacing (checked against codex-cli
		// 0.156.1 `codex mcp list`), so each operator server is disabled by name.
		for _, n := range req.UserServers {
			if !tomlBareKey(n) {
				return Invocation{}, fmt.Errorf("codex MCP server %q cannot be disabled by a dotted -c key", n)
			}
			args = append(args, "-c", "mcp_servers."+n+".enabled=false")
		}
	}
	var env []string
	for _, s := range req.Servers {
		if !tomlBareKey(s.Name) {
			return Invocation{}, fmt.Errorf("MCP server name %q is not a bare TOML key", s.Name)
		}
		p := "mcp_servers." + s.Name + "."
		args = append(args, "-c", p+"command="+tomlString(s.Command), "-c", p+"args="+tomlStringArray(s.Args))
		// Values travel in codex's environment and are forwarded by name (env_vars),
		// so credentials stay out of the command line.
		keys := sortedKeys(s.Env)
		if len(keys) > 0 {
			args = append(args, "-c", p+"env_vars="+tomlStringArray(keys))
		}
		for _, k := range keys {
			env = append(env, k+"="+s.Env[k])
		}
	}
	args = append(args, req.HookArgs...)
	args = append(args, req.Client.Args...)
	args = append(args, "-") // prompt from stdin
	return Invocation{Bin: binOr(req.Client, "codex"), Args: args, Env: env, Stdin: prompt}, nil
}

func (codexDriver) Parse(r io.Reader, xmServer string) Transcript {
	t := Transcript{ToolCalls: map[string]int{}, CostSource: CostUnpriced, UsageSource: "turn.completed"}
	var input, cached, cacheWrite, output, reasoning int64
	turnsWithUsage, failed := 0, false
	// codex emits an error event for retryable errors too (a stream reconnect, then
	// willRetry): it is fatal only when no turn.completed follows it
	pendingErr, errPending := "", false
	eachJSONLine(r, &t, func(ev map[string]any) {
		switch str(ev["type"]) {
		case "item.completed":
			it := obj(ev["item"])
			switch str(it["type"]) {
			case "mcp_tool_call":
				server, tool := str(it["server"]), str(it["tool"])
				t.ToolCalls["mcp__"+server+"__"+tool]++
				text := ""
				for _, c := range arr(obj(it["result"])["content"]) {
					if s := str(obj(c)["text"]); s != "" {
						text += s
					}
				}
				isErr := str(it["status"]) == "failed" || it["error"] != nil
				if text == "" && isErr {
					text = str(obj(it["error"])["message"])
				}
				res := ToolResult{Tool: tool, Text: text, Bytes: len(text), IsError: isErr}
				if xmServer != "" && server == xmServer {
					t.XmResults = append(t.XmResults, res)
				} else {
					res.Tool = server + "." + tool
					t.PeerResults = append(t.PeerResults, res)
				}
			case "command_execution":
				t.ToolCalls["shell"]++
			case "file_change":
				t.ToolCalls["apply_patch"]++
			case "web_search":
				t.ToolCalls["web_search"]++
			}
		case "turn.completed":
			t.FinalEvent, t.FinalKind = true, "turn.completed"
			t.NumTurns++
			u := obj(ev["usage"])
			if u != nil {
				turnsWithUsage++
			}
			input += int64(num(u["input_tokens"]))
			cached += int64(num(u["cached_input_tokens"]))
			cacheWrite += int64(num(u["cache_write_input_tokens"]))
			output += int64(num(u["output_tokens"]))
			reasoning += int64(num(u["reasoning_output_tokens"]))
			pendingErr, errPending = "", false
		case "turn.failed":
			t.FinalEvent, t.FinalKind = true, "turn.failed"
			t.NumTurns++
			t.IsError = true
			failed = true // a failed turn carries no usage, so the session total is unknown
			t.ErrorText = str(obj(ev["error"])["message"])
		case "error":
			pendingErr, errPending = firstNonEmpty(str(ev["message"]), pendingErr), true // the last one says why it gave up
		}
	})
	if errPending {
		t.IsError = true
		t.ErrorText = firstNonEmpty(t.ErrorText, pendingErr)
	}
	// OpenAI usage counts cached reads and cache writes inside input_tokens and
	// reasoning inside output_tokens (codex-rs exec_events.rs Usage); split the cache
	// out so Input is the uncached share.
	t.Usage = Usage{Input: max(input-cached-cacheWrite, 0), CacheRead: cached, CacheWrite: cacheWrite, Output: output, Reasoning: reasoning,
		Total: input + output}
	t.UsageReported = turnsWithUsage > 0 && !failed
	return t
}

// ---- pi ----

type piDriver struct{}

func (piDriver) Interactive() bool { return true }

func (piDriver) Build(req DriverRequest, _ string) (Invocation, error) {
	args := []string{"--mode", "rpc", "--no-session"}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.Arm.IsolateMCP {
		args = append(args, "--no-extensions")
	}
	var env []string
	if req.Arm.UsesStack {
		if req.Client.Extension == "" {
			return Invocation{}, errors.New("pi: clients.pi.extension (the xMustard Pi adapter) is required for xMustard arms")
		}
		args = append(args, "-e", req.Client.Extension)
		for _, k := range sortedKeys(req.PiEnv) {
			env = append(env, k+"="+req.PiEnv[k])
		}
	}
	args = append(args, req.HookArgs...)
	args = append(args, req.Client.Args...)
	return Invocation{Bin: binOr(req.Client, "pi"), Args: args, Env: env}, nil
}

const (
	piPromptID = "xm-eval-prompt"
	piStatsID  = "xm-eval-stats"
)

func (piDriver) Parse(r io.Reader, _ string) Transcript {
	t := Transcript{ToolCalls: map[string]int{}, CostSource: CostUnpriced}
	var msgUsage Usage
	var msgCost float64
	msgCostSeen := false
	eachJSONLine(r, &t, func(ev map[string]any) {
		switch str(ev["type"]) {
		case "response":
			switch str(ev["command"]) {
			case "prompt":
				if success, ok := ev["success"].(bool); ok && !success {
					t.IsError = true
					t.ErrorText = str(ev["error"])
				}
			case "get_session_stats":
				if boolean(ev["success"]) {
					d := obj(ev["data"])
					tok := obj(d["tokens"])
					t.FinalEvent, t.FinalKind = true, "get_session_stats"
					t.UsageReported = tok != nil
					t.Usage = Usage{
						Input:      int64(num(tok["input"])),
						Output:     int64(num(tok["output"])),
						CacheRead:  int64(num(tok["cacheRead"])),
						CacheWrite: int64(num(tok["cacheWrite"])),
						Total:      int64(num(tok["total"])),
					}
					t.UsageSource = "get_session_stats"
					if c, ok := d["cost"].(float64); ok {
						t.CostUSD, t.CostSource = &c, CostClientFinal
					}
				}
			}
		case "message_end":
			m := obj(ev["message"])
			if str(m["role"]) != "assistant" {
				return
			}
			if s := str(m["model"]); s != "" {
				t.Model = s
			}
			if str(m["stopReason"]) == "error" {
				t.IsError = true
				t.ErrorText = firstNonEmpty(str(m["errorMessage"]), t.ErrorText)
			}
			u := obj(m["usage"])
			msgUsage.Input += int64(num(u["input"]))
			msgUsage.Output += int64(num(u["output"]))
			msgUsage.CacheRead += int64(num(u["cacheRead"]))
			msgUsage.CacheWrite += int64(num(u["cacheWrite"]))
			msgUsage.Reasoning += int64(num(u["reasoning"]))
			msgUsage.Total += int64(num(u["totalTokens"]))
			if c, ok := obj(u["cost"])["total"].(float64); ok {
				msgCost += c
				msgCostSeen = true
			}
		case "turn_end":
			t.NumTurns++
		case "tool_execution_end":
			name := str(ev["toolName"])
			t.ToolCalls[name]++
			if slices.Contains(xmustardTools, name) {
				text := contentText(obj(ev["result"])["content"])
				t.XmResults = append(t.XmResults, ToolResult{Tool: name, Text: text, Bytes: len(text), IsError: boolean(ev["isError"])})
			}
		}
	})
	if !t.FinalEvent {
		// No stats response: report the per-message sums, labelled as such.
		t.Usage, t.UsageSource = msgUsage, "message_end"
		if msgCostSeen {
			c := math.Round(msgCost*1e9) / 1e9 // summing float costs; drop the ulp noise
			t.CostUSD, t.CostSource = &c, CostClientMessage
		}
	} else {
		t.Usage.Reasoning = msgUsage.Reasoning
	}
	return t
}

// ---- opencode ----

// opencodeDriver runs OpenCode 2.x's one-shot headless run:
//
//	opencode run --standalone --auto --format json	the prompt on stdin
//
// `--standalone` gives the run a private server, so it cannot touch the operator's
// background service; `--archived` keeps the session out of the inbox. OpenCode has no
// `--ephemeral`/`--no-session` flag, so the driver points HOME and every XDG directory
// at the private ConfigDir: a run never reads the operator's config or writes a session
// into their store, and the harness removes the tree with the workRoot. The JSON stream
// (checked against 2.4.5) emits step_start, text, reasoning, tool_use, step_finish and
// error events; each step_finish carries the step's `tokens` and `cost`, which summed
// are the session's accounting, and each tool_use carries the call's model text (a
// failed call's text is its state.error, recorded with IsError). The stream names no
// MCP server inventory, so Parse leaves Transcript.MCPServers empty: the report's
// baseline-contamination guard ("baseline run had an operator MCP server") does not
// cover this driver, and a baseline opencode run's hygiene rests on the harness's
// isolation (a private OPENCODE_CONFIG holding only the arm's servers).
type opencodeDriver struct{}

func (opencodeDriver) Interactive() bool { return false }

func (opencodeDriver) Build(req DriverRequest, prompt string) (Invocation, error) {
	args := []string{"run", "--standalone", "--auto", "--format", "json", "--archived"}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if len(req.HookArgs) > 0 {
		return Invocation{}, errors.New("opencode: hook arguments are not wired yet (the WS-40b plugin is configured through opencode.json, which this driver writes from clients.opencode.args)")
	}
	// OpenCode reads its config from -c/--config, or $OPENCODE_CONFIG when one is given.
	// The driver writes one file into the private ConfigDir, so a project's own
	// opencode.json cannot leak in and server credentials stay off the command line.
	var env []string
	if req.ConfigDir != "" {
		// a hermetic client: no operator config, no session store, no autoupdate
		home := filepath.Join(req.ConfigDir, "home")
		for _, d := range []struct{ name, sub string }{
			{"HOME", home}, {"XDG_CONFIG_HOME", filepath.Join(home, ".config")}, {"XDG_DATA_HOME", filepath.Join(home, ".local", "share")},
			{"XDG_STATE_HOME", filepath.Join(home, ".local", "state")}, {"XDG_CACHE_HOME", filepath.Join(home, ".cache")},
		} {
			if err := os.MkdirAll(d.sub, 0o700); err != nil {
				return Invocation{}, err
			}
			env = append(env, d.name+"="+d.sub)
		}
		env = append(env, "OPENCODE_DISABLE_AUTOUPDATE=1")
		cfg := map[string]any{}
		if req.Arm.IsolateMCP {
			// isolated arms: only the servers this arm supplies, under the 2.x `mcp.servers`
			// form (the native placement). OpenCode merges a project config over this one, so
			// the arm's servers win by being the only ones here.
			servers := map[string]any{}
			for _, s := range req.Servers {
				entry := map[string]any{"type": "local", "command": append([]string{s.Command}, s.Args...)}
				if len(s.Env) > 0 {
					entry["environment"] = s.Env
				}
				servers[s.Name] = entry
			}
			cfg["mcp"] = map[string]any{"servers": servers}
		}
		if req.Model != "" {
			cfg["model"] = req.Model
		}
		b, err := json.Marshal(cfg)
		if err != nil {
			return Invocation{}, err
		}
		path := filepath.Join(req.ConfigDir, "opencode.json")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			return Invocation{}, err
		}
		env = append(env, "OPENCODE_CONFIG="+path)
	}
	args = append(args, req.Client.Args...)
	return Invocation{Bin: binOr(req.Client, defaultBin("opencode")), Args: args, Env: env, Stdin: prompt}, nil
}

func (opencodeDriver) Parse(r io.Reader, xmServer string) Transcript {
	t := Transcript{ToolCalls: map[string]int{}, CostSource: CostUnpriced, UsageSource: "step_finish"}
	var costSeen bool
	var cost float64
	eachJSONLine(r, &t, func(ev map[string]any) {
		part := obj(ev["part"])
		switch str(ev["type"]) {
		case "step_start":
			t.NumTurns++
		case "tool_use":
			name := str(part["tool"])
			t.ToolCalls[name]++
			state := obj(part["state"])
			isErr := str(state["status"]) == "error"
			var text string
			if isErr {
				// a failed call's model text is state.error (a string or content blocks); it is
				// recorded with IsError so memoryMetrics counts a failed remember/verify as
				// failed, not absent, as the other drivers do
				text = contentText(state["error"])
			} else if str(state["status"]) == "completed" {
				// OpenCode registers another server's MCP tool as "<server>_<tool>" and carries
				// its `metadata.content` text blocks; a built-in's output is `state.output`.
				text = contentText(obj(state["metadata"])["content"])
			}
			if !isErr && text == "" {
				return
			}
			res := ToolResult{Tool: name, Text: text, Bytes: len(text), IsError: isErr}
			if xmServer != "" && strings.HasPrefix(name, xmServer+"_") {
				res.Tool = strings.TrimPrefix(name, xmServer+"_")
				t.XmResults = append(t.XmResults, res)
			} else if strings.Contains(name, "_") {
				t.PeerResults = append(t.PeerResults, res)
			}
		case "step_finish":
			tok := obj(part["tokens"])
			cache := obj(tok["cache"])
			t.Usage.Input += int64(num(tok["input"]))
			t.Usage.Output += int64(num(tok["output"]))
			t.Usage.Reasoning += int64(num(tok["reasoning"]))
			t.Usage.CacheRead += int64(num(cache["read"]))
			t.Usage.CacheWrite += int64(num(cache["write"]))
			if c, ok := part["cost"].(float64); ok {
				cost += c
				costSeen = true
			}
			// every step that finished is a completed final event: the run may end with
			// step_finish and no separate result event
			t.FinalEvent, t.FinalKind = true, "step_finish"
		case "error":
			t.IsError = true
			t.ErrorText = firstNonEmpty(str(obj(ev["error"])["message"]), t.ErrorText)
		}
	})
	t.Usage.Total = t.Usage.Input + t.Usage.CacheRead + t.Usage.CacheWrite + t.Usage.Output
	t.UsageReported = t.FinalEvent && !t.IsError
	if costSeen {
		c := math.Round(cost*1e9) / 1e9
		t.CostUSD, t.CostSource = &c, CostClientFinal
	}
	return t
}

// ---- running a client ----

// ClientExit is how a client process ended.
type ClientExit struct {
	PID      int   `json:"pid"` // process-group leader; the group is dead when the record is written
	ExitCode int   `json:"exit_code"`
	TimedOut bool  `json:"timed_out,omitempty"`
	Canceled bool  `json:"canceled,omitempty"`
	WallMS   int64 `json:"wall_ms"`
}

// runClient starts the client in its own process group, feeds it the prompt (one-shot
// on stdin, or over Pi's RPC session), tees stdout to transcriptPath and stderr to
// stderrPath, and kills the whole group on exit, timeout or cancellation. onStart
// receives the leader pid (for RSS attribution).
func runClient(ctx context.Context, d Driver, inv Invocation, dir, prompt, transcriptPath, stderrPath string, timeout time.Duration, onStart func(pid int)) (ClientExit, error) {
	var ex ClientExit
	tf, err := os.Create(transcriptPath)
	if err != nil {
		return ex, err
	}
	defer tf.Close()
	ef, err := os.Create(stderrPath)
	if err != nil {
		return ex, err
	}
	defer ef.Close()

	cmd := exec.Command(inv.Bin, inv.Args...)
	cmd.Dir = dir
	cmd.Env = append(append(scrubbedEnv(), "PWD="+dir), inv.Env...)
	cmd.Stderr = ef
	// stdout goes through a pipe the harness reads line by line (Pi answers events);
	// WaitDelay force-closes it if a straggler still holds it after the client exits.
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.WaitDelay = 2 * time.Second
	var stdin io.WriteCloser
	if d.Interactive() {
		if stdin, err = cmd.StdinPipe(); err != nil {
			return ex, err
		}
	} else {
		cmd.Stdin = strings.NewReader(inv.Stdin)
	}
	start := time.Now()
	if err := startGroup(cmd); err != nil {
		return ex, fmt.Errorf("start %s: %w", inv.Bin, err)
	}
	pid := cmd.Process.Pid
	ex.PID = pid
	if onStart != nil {
		onStart(pid)
	}

	pumpDone := make(chan error, 1)
	go func() {
		var err error
		if d.Interactive() {
			err = piSession(pr, tf, stdin, prompt)
		} else {
			_, err = io.Copy(tf, pr)
		}
		_, _ = io.Copy(io.Discard, pr) // keep draining so the writer never blocks
		pumpDone <- err
	}()
	waitDone := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = pw.Close()
		waitDone <- err
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var waitErr error
	select {
	case waitErr = <-waitDone:
	case <-timer.C:
		ex.TimedOut = true
		killGroup(pid, 3*time.Second)
		waitErr = <-waitDone
	case <-ctx.Done():
		ex.Canceled = true
		killGroup(pid, 3*time.Second)
		waitErr = <-waitDone
	}
	ex.WallMS = time.Since(start).Milliseconds()
	// Stragglers (MCP servers, background shells) die with the run.
	killGroup(pid, 2*time.Second)
	pumpErr := <-pumpDone
	ex.ExitCode = -1
	if cmd.ProcessState != nil {
		ex.ExitCode = cmd.ProcessState.ExitCode()
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) && !errors.Is(waitErr, exec.ErrWaitDelay) && !ex.TimedOut && !ex.Canceled {
		return ex, waitErr
	}
	if pumpErr != nil && !ex.TimedOut && !ex.Canceled {
		return ex, fmt.Errorf("read client output: %w", pumpErr)
	}
	return ex, nil
}

// piSession drives one Pi RPC exchange: send the prompt; when the agent settles (or
// the prompt is refused) ask for session stats; close stdin once they arrive so Pi
// exits. Every stdout line is copied to the transcript.
func piSession(stdout io.Reader, transcript io.Writer, stdin io.WriteCloser, prompt string) error {
	var once sync.Once
	closeIn := func() { once.Do(func() { _ = stdin.Close() }) }
	defer closeIn()
	write := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = stdin.Write(append(b, '\n'))
		return err
	}
	if err := write(map[string]any{"id": piPromptID, "type": "prompt", "message": prompt}); err != nil {
		return err
	}
	statsAsked := false
	askStats := func() {
		if !statsAsked {
			statsAsked = true
			if write(map[string]any{"id": piStatsID, "type": "get_session_stats"}) != nil {
				closeIn()
			}
		}
	}
	br := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			if _, werr := transcript.Write(line); werr != nil {
				return werr
			}
			var ev map[string]any
			if json.Unmarshal(bytes.TrimSpace(line), &ev) == nil {
				switch str(ev["type"]) {
				case "agent_settled":
					askStats()
				case "response":
					switch {
					case str(ev["id"]) == piStatsID:
						closeIn()
					case str(ev["id"]) == piPromptID && !boolean(ev["success"]):
						askStats()
					}
				}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// ---- small JSON helpers ----

func eachJSONLine(r io.Reader, t *Transcript, fn func(map[string]any)) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if s := bytes.TrimSpace(line); len(s) > 0 {
			var ev map[string]any
			if json.Unmarshal(s, &ev) == nil {
				t.Events++
				fn(ev)
			} else {
				t.UnparsedLines++
			}
		}
		if err != nil {
			return
		}
	}
}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func arr(v any) []any {
	a, _ := v.([]any)
	return a
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

func boolean(v any) bool {
	b, _ := v.(bool)
	return b
}

// contentText flattens an MCP/Anthropic content value (a string or a list of text
// blocks) into the text the model saw.
func contentText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var b strings.Builder
	for _, c := range arr(v) {
		if s := str(obj(c)["text"]); s != "" {
			b.WriteString(s)
		}
	}
	return b.String()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func tomlBareKey(k string) bool {
	if k == "" {
		return false
	}
	for _, r := range k {
		if !(r == '_' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

// tomlString encodes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlStringArray(list []string) string {
	parts := make([]string, len(list))
	for i, s := range list {
		parts[i] = tomlString(s)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// codexUserServers lists the MCP servers the operator configured for codex, so the
// isolated arms can disable each one. It runs `codex mcp list --json`, which makes no
// model call.
func codexUserServers(bin string) ([]string, error) {
	cmd := exec.Command(bin, "mcp", "list", "--json")
	cmd.Env = scrubbedEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("codex mcp list --json: %w", err)
	}
	var list []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("codex mcp list --json: %w", err)
	}
	names := make([]string, 0, len(list))
	for _, s := range list {
		names = append(names, s.Name)
	}
	sort.Strings(names)
	return names, nil
}

// clientVersion records `<bin> --version` for the run manifest (no model call).
func clientVersion(bin string) string {
	cmd := exec.Command(bin, "--version")
	cmd.Env = scrubbedEnv()
	out, err := cmd.Output()
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	return strings.TrimSpace(string(out))
}
