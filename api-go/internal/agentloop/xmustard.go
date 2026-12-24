package agentloop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"xmustard/api-go/internal/modelrelay"
)

const (
	maxAPIResponse = 1 << 20
	apiCallTimeout = 60 * time.Second // the Pi adapter's bound (integrations/pi/src/config.ts)
	maxAPITools    = 32
)

// XMustardConfig says how to reach the running xMustard API.
type XMustardConfig struct {
	BaseURL     string
	Token       string // optional; sent as a bearer token and never reported
	WorkspaceID string // empty: the registered workspace that contains Root
	Root        string
	ReadOnly    bool // open the session in the API's read-only mode
}

// XMustard is one MCP session (Streamable HTTP, /mcp) with the API. The tool table comes
// from tools/list, so the agent offers what the API serves this caller and no more.
type XMustard struct {
	cfg     XMustardConfig
	http    *http.Client
	mcpURL  string
	session string
	nextID  int
	tools   []modelrelay.Tool
}

var errSessionGone = errors.New("the MCP session ended")

// Connect resolves the workspace, opens a session and reads the tool table.
func Connect(ctx context.Context, cfg XMustardConfig) (*XMustard, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, errors.New("the xMustard API base must be an http or https URL without credentials")
	}
	cfg.BaseURL = u.String()
	if strings.ContainsAny(cfg.Token, "\r\n") {
		return nil, errors.New("the xMustard token holds a line break")
	}
	x := &XMustard{cfg: cfg, http: &http.Client{
		// The API is local: no proxy, and no redirect that could carry the token away.
		Transport:     &http.Transport{MaxIdleConns: 2, IdleConnTimeout: 60 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if x.cfg.WorkspaceID == "" {
		if x.cfg.WorkspaceID, err = x.findWorkspace(ctx); err != nil {
			return nil, err
		}
	}
	q := url.Values{"workspace": {x.cfg.WorkspaceID}, "mode": {"full"}}
	if cfg.ReadOnly {
		q.Set("mode", "readonly")
	}
	x.mcpURL = cfg.BaseURL + "/mcp?" + q.Encode()
	if err := x.open(ctx); err != nil {
		return nil, err
	}
	return x, nil
}

// findWorkspace maps the root to the registered workspace with the longest root that
// contains it. It never registers one; that is the operator's step, as in the Pi adapter
// (integrations/pi/src/workspace.ts).
func (x *XMustard) findWorkspace(ctx context.Context) (string, error) {
	body, _, status, err := x.send(ctx, http.MethodGet, x.cfg.BaseURL+"/api/workspaces", nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("xMustard GET /api/workspaces answered %d: %s", status, apiMessage(body))
	}
	var list []struct {
		ID   string `json:"workspace_id"`
		Root string `json:"root_path"`
	}
	if json.Unmarshal(body, &list) != nil {
		return "", errors.New("xMustard GET /api/workspaces answered something that is not a workspace list")
	}
	best, bestLen := "", -1
	for _, w := range list {
		root, err := filepath.EvalSymlinks(w.Root)
		if w.Root == "" || err != nil {
			continue
		}
		if rel, err := filepath.Rel(root, x.cfg.Root); err == nil && filepath.IsLocal(rel) && len(root) > bestLen {
			best, bestLen = w.ID, len(root)
		}
	}
	if best == "" {
		return "", fmt.Errorf("%s is not inside a workspace registered with xMustard; register it first or set XMUSTARD_WORKSPACE_ID", x.cfg.Root)
	}
	return best, nil
}

// open leaves no session behind when it fails, also when a cancelled turn cuts it short;
// Call then opens one again.
func (x *XMustard) open(ctx context.Context) error {
	err := x.handshake(ctx)
	if err != nil {
		x.session = ""
	}
	return err
}

func (x *XMustard) handshake(ctx context.Context) error {
	x.session = ""
	if _, err := x.rpc(ctx, "initialize", map[string]any{"protocolVersion": "2025-06-18",
		"capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "xmustard-agent", "version": "0"}}); err != nil {
		return err
	}
	if x.session == "" {
		return errors.New("xMustard opened no MCP session")
	}
	if _, _, _, err := x.post(ctx, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return err
	}
	raw, err := x.rpc(ctx, "tools/list", map[string]any{})
	if err != nil {
		return err
	}
	var list struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return errors.New("xMustard tools/list is not a tool list")
	}
	x.tools = nil
	for _, t := range list.Tools {
		if len(x.tools) < maxAPITools && !localNames[t.Name] {
			x.tools = append(x.tools, modelrelay.Tool{Name: t.Name, Description: t.Description, Parameters: t.InputSchema})
		}
	}
	return nil
}

// Tools is the served tool table, in the API's order.
func (x *XMustard) Tools() []modelrelay.Tool { return x.tools }

// Call runs one tool. isError covers the tool's own refusals; err means no answer came.
func (x *XMustard) Call(ctx context.Context, name string, args json.RawMessage) (text string, isError bool, err error) {
	if x.session == "" {
		if err := x.open(ctx); err != nil {
			return "", true, err
		}
	}
	params := map[string]any{"name": name, "arguments": args}
	raw, err := x.rpc(ctx, "tools/call", params)
	if errors.Is(err, errSessionGone) {
		// The API drops idle sessions and forgets them on restart. The refused call did not
		// run, so opening a new session and sending it again repeats nothing.
		if err = x.open(ctx); err == nil {
			raw, err = x.rpc(ctx, "tools/call", params)
		}
	}
	if err != nil {
		return "", true, err
	}
	var res struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if json.Unmarshal(raw, &res) != nil {
		return "", true, fmt.Errorf("xMustard %s answered something that is not a tool result", name)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if b.Len() > 0 && c.Text != "" {
			b.WriteByte('\n')
		}
		b.WriteString(c.Text)
	}
	return b.String(), res.IsError, nil
}

// Close ends the session.
func (x *XMustard) Close() {
	if x.session == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, _, _ = x.send(ctx, http.MethodDelete, x.mcpURL, nil)
	x.session = ""
}

func (x *XMustard) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	x.nextID++
	body, header, status, err := x.post(ctx, map[string]any{"jsonrpc": "2.0", "id": x.nextID, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound && x.session != "" {
		return nil, errSessionGone
	}
	var reply struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &reply) != nil {
		return nil, fmt.Errorf("xMustard %s answered %d: %s", method, status, apiMessage(body))
	}
	if reply.Error != nil {
		msg, _ := clip(reply.Error.Message, 1024)
		return nil, fmt.Errorf("xMustard %s: %s", method, msg)
	}
	if method == "initialize" {
		x.session = header.Get("Mcp-Session-Id")
	}
	return reply.Result, nil
}

func (x *XMustard) post(ctx context.Context, msg any) ([]byte, http.Header, int, error) {
	b, err := json.Marshal(msg)
	if err != nil {
		return nil, nil, 0, errors.New("the tool arguments are not valid JSON")
	}
	return x.send(ctx, http.MethodPost, x.mcpURL, b)
}

func (x *XMustard) send(ctx context.Context, method, target string, body []byte) ([]byte, http.Header, int, error) {
	callCtx, cancel := context.WithTimeout(ctx, apiCallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, nil, 0, errors.New("the xMustard request cannot be built")
	}
	// JSON only: the API then answers with one document instead of an event stream.
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if x.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+x.cfg.Token)
	}
	if x.session != "" {
		req.Header.Set("Mcp-Session-Id", x.session)
	}
	resp, err := x.http.Do(req)
	if err == nil {
		defer resp.Body.Close()
		var out []byte
		if out, err = io.ReadAll(io.LimitReader(resp.Body, maxAPIResponse+1)); err == nil {
			if len(out) > maxAPIResponse {
				return nil, nil, 0, fmt.Errorf("the xMustard answer exceeds %d bytes; narrow the request", maxAPIResponse)
			}
			return out, resp.Header, resp.StatusCode, nil
		}
	}
	switch {
	case ctx.Err() != nil:
		return nil, nil, 0, ctx.Err()
	case callCtx.Err() != nil:
		return nil, nil, 0, fmt.Errorf("the xMustard API did not answer within %s", apiCallTimeout)
	}
	return nil, nil, 0, fmt.Errorf("the xMustard API is unreachable at %s", x.cfg.BaseURL)
}

// apiMessage quotes the API's error text, bounded.
func apiMessage(body []byte) string {
	var e struct {
		Error json.RawMessage `json:"error"`
	}
	msg := string(body)
	if json.Unmarshal(body, &e) == nil && len(e.Error) > 0 {
		var obj struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(e.Error, &msg) != nil && json.Unmarshal(e.Error, &obj) == nil {
			msg = obj.Message
		}
	}
	msg, _ = clip(strings.TrimSpace(msg), 512)
	return msg
}
