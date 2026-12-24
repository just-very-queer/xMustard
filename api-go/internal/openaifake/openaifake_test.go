package openaifake

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func post(t *testing.T, s *Server, body string) (int, string, error) {
	t.Helper()
	resp, err := http.Post(s.BaseURL()+"/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

func TestTurnsAreServedPerModelInOrder(t *testing.T) {
	s, err := Start(Script{
		"big":    {{Events: []Event{{Text: "one"}, {Finish: "stop"}}}, {Status: 429, Body: "slow"}},
		AnyModel: {{Events: []Event{{Text: "other"}}, NoDone: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if code, b, _ := post(t, s, `{"model":"big","stream":true}`); code != 200 || !strings.Contains(b, `"content":"one"`) || !strings.HasSuffix(b, "data: [DONE]\n\n") {
		t.Fatalf("first turn: %d %s", code, b)
	}
	if code, b, _ := post(t, s, `{"model":"small","stream":true}`); code != 200 || !strings.Contains(b, "other") || strings.Contains(b, "[DONE]") {
		t.Fatalf("fallback turn: %d %s", code, b)
	}
	if code, b, _ := post(t, s, `{"model":"big","stream":true}`); code != 429 || b != "slow" {
		t.Fatalf("status turn: %d %s", code, b)
	}
	if code, _, _ := post(t, s, `{"model":"big","stream":true}`); code != 500 {
		t.Fatalf("an exhausted script answered %d", code)
	}
	if got := s.Requests(); len(got) != 4 || got[1].Model != "small" {
		t.Fatalf("recorded %d requests", len(got))
	}
}

func TestCutTearsTheConnection(t *testing.T) {
	s, err := Start(Script{AnyModel: {{Events: []Event{{Text: "half"}}, Cut: true}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, b, err := post(t, s, `{"model":"m","stream":true}`); err == nil || !strings.Contains(b, "half") {
		t.Fatalf("want a read error after the scripted text, got err=%v body=%q", err, b)
	}
}

func TestExpectRefusesARequestWithoutTheText(t *testing.T) {
	s, err := Start(Script{AnyModel: {{Expect: []string{"needle"}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if code, b, _ := post(t, s, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hay"}]}`); code != 400 || !strings.Contains(b, "needle") {
		t.Fatalf("%d %s", code, b)
	}
}

func TestParseScriptRefusesUnknownFields(t *testing.T) {
	if _, err := ParseScript(strings.NewReader(`{"m":[{"expects":["x"]}]}`)); err == nil {
		t.Fatal("a misspelled field was accepted")
	}
}

func TestSplitArgumentsKeepHalfCharacters(t *testing.T) {
	ev := Event{ToolCall: &ToolCall{ID: "c", Name: "f", Arguments: `"é"`, SplitBytes: 2}}
	chunks := ev.chunks("m")
	if len(chunks) != 3 || !strings.Contains(string(chunks[1]), "\"\\\"\xc3\"") || !strings.Contains(string(chunks[2]), "\xa9") {
		t.Fatalf("%q", chunks)
	}
}
