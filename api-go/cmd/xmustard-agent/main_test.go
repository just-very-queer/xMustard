package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xmustard/api-go/internal/agentloop"
	"xmustard/api-go/internal/openaifake"
)

const testKey = "test-model-key-0000001"

// stubAPI speaks just enough of /mcp for a run: the protocol itself is tested against
// the real endpoint in internal/agentloop.
func stubAPI(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		w.Header().Set("Mcp-Session-Id", "s")
		result := `{}`
		switch m.Method {
		case "notifications/initialized":
			w.WriteHeader(202)
			return
		case "tools/list":
			result = `{"tools":[{"name":"ground","description":"d","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			result = `{"content":[{"type":"text","text":"clean tree"}]}`
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + jsonInt(m.ID) + `,"result":` + result + `}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func jsonInt(n int) string { b, _ := json.Marshal(n); return string(b) }

func agent(t *testing.T, turns []openaifake.Turn, extra ...string) (int, string, string, *openaifake.Server) {
	t.Helper()
	fake, err := openaifake.Start(openaifake.Script{openaifake.AnyModel: turns})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	env := map[string]string{"XMUSTARD_MODEL_API_KEY": testKey, "XMUSTARD_MODEL_BASE_URL": fake.BaseURL(),
		"XMUSTARD_ORCHESTRATOR_MODEL": "big", "XMUSTARD_API_BASE": stubAPI(t), "XMUSTARD_WORKSPACE_ID": "ws"}
	var out, errOut bytes.Buffer
	code := run(context.Background(), append([]string{"-p", "do it", "-workspace", t.TempDir()}, extra...),
		func(k string) string { return env[k] }, console{}, &out, &errOut)
	if s := out.String() + errOut.String(); strings.Contains(s, testKey) {
		t.Fatalf("the key was printed:\n%s", s)
	}
	return code, out.String(), errOut.String(), fake
}

func twoTurns() []openaifake.Turn {
	return []openaifake.Turn{
		{Events: []openaifake.Event{{Text: "Looking.\x1b[31m"}, {ToolCall: &openaifake.ToolCall{ID: "1", Name: "list", Arguments: "{}"}}, {Finish: "tool_calls"}}},
		{Events: []openaifake.Event{{Text: "All "}, {Text: "good."}, {Finish: "stop"}, {Usage: &openaifake.Usage{Prompt: 70, Cached: 60, Completion: 5}}}},
	}
}

func TestPrintMode(t *testing.T) {
	code, out, _, fake := agent(t, twoTurns())
	if code != exitCompleted || fake.Requests()[0].Authorization != "Bearer "+testKey {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, want := range []string{"> ground {} (ok, 10 bytes", "Looking.[31m\n> list {} (ok, ", "All good.\noutcome: completed\n", "first event", "~estimated", "reported", "70     60"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Error("an escape sequence reached the terminal")
	}
}

func TestJSONMode(t *testing.T) {
	code, out, errOut, _ := agent(t, twoTurns(), "--json")
	var types []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var e agentloop.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("%v in %q", err, line)
		}
		types = append(types, e.Type)
	}
	want := "tool_call tool_result model_request text_delta usage tool_call tool_result model_request text_delta text_delta usage outcome"
	if got := strings.Join(types, " "); code != 0 || got != want || !strings.Contains(errOut, "first event") {
		t.Fatalf("exit %d, events %q, stderr %q", code, got, errOut)
	}
}

func TestExitStatus(t *testing.T) {
	list := openaifake.Turn{Events: []openaifake.Event{{ToolCall: &openaifake.ToolCall{ID: "1", Name: "list", Arguments: "{}"}}, {Finish: "tool_calls"}}}
	if code, out, _, _ := agent(t, []openaifake.Turn{{Status: 401, Body: `{"error":{"message":"bad key ` + testKey + `"}}`}}); code != exitFailed || !strings.Contains(out, "auth") {
		t.Errorf("auth failure: exit %d\n%s", code, out)
	}
	if code, _, _, _ := agent(t, []openaifake.Turn{list, list, list}, "-max-steps", "2"); code != exitLimit {
		t.Errorf("step cap: exit %d", code)
	}
	for _, o := range []agentloop.Outcome{agentloop.Failed, agentloop.Cancelled, agentloop.StepCap, agentloop.TokenCap, agentloop.OutputLimit, "new"} {
		if exitStatus(o) == 0 {
			t.Errorf("%s exits 0", o)
		}
	}
}

func TestConfigurationErrors(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "k")
	_ = os.WriteFile(empty, []byte("\n"), 0o600)
	base := map[string]string{"XMUSTARD_MODEL_BASE_URL": "http://127.0.0.1:1/v1", "XMUSTARD_ORCHESTRATOR_MODEL": "m", "XMUSTARD_API_BASE": "http://127.0.0.1:1", "XMUSTARD_WORKSPACE_ID": "w"}
	for name, tc := range map[string]struct {
		args []string
		drop string
	}{
		"empty task":  {[]string{"-p", " "}, ""},
		"no session":  {nil, ""}, // interactive, without an API
		"no endpoint": {[]string{"-p", "x"}, "XMUSTARD_MODEL_BASE_URL"},
		"no model":    {[]string{"-p", "x"}, "XMUSTARD_ORCHESTRATOR_MODEL"},
		"stray word":  {[]string{"-p", "x", "y"}, ""},
		"key as flag": {[]string{"-p", "x", "--api-key", "k"}, ""},
		"no key file": {[]string{"-p", "x", "--api-key-file", "/no/such"}, ""},
		"empty key":   {[]string{"-p", "x", "--api-key-file", empty}, ""},
		"no API":      {[]string{"-p", "x"}, ""},
		"no root":     {[]string{"-p", "x", "-workspace", "/no/such"}, ""},
	} {
		var errOut bytes.Buffer
		code := run(context.Background(), tc.args, func(k string) string {
			if k == tc.drop {
				return ""
			}
			return base[k]
		}, console{}, &bytes.Buffer{}, &errOut)
		if code != exitUsage || errOut.Len() == 0 {
			t.Errorf("%s: exit %d, %q", name, code, errOut.String())
		}
	}
}

func TestSentInClear(t *testing.T) {
	for base, want := range map[string]bool{"http://127.0.0.1:1/v1": false, "http://localhost/v1": false, "http://[::1]/v1": false,
		"https://example.com/v1": false, "http://example.com/v1": true, "http://192.168.1.2/v1": true} {
		if sentInClear(base) != want {
			t.Errorf("%s", base)
		}
	}
}
