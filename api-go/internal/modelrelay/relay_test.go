package modelrelay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"xmustard/api-go/internal/openaifake"
)

const testKey = "test-key-not-a-secret-0001"

func start(t *testing.T, turns ...openaifake.Turn) (*openaifake.Server, *Client) {
	t.Helper()
	s, err := openaifake.Start(openaifake.Script{openaifake.AnyModel: turns})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	c, err := New(Config{BaseURL: s.BaseURL(), APIKey: testKey})
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

func req() Request {
	return Request{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}},
		Tools: []Tool{{Name: "read", Description: "reads", Parameters: json.RawMessage(`{"type":"object"}`)}}}
}

func wantClass(t *testing.T, err error, want Class) *Failure {
	t.Helper()
	var f *Failure
	if !errors.As(err, &f) || f.Class != want {
		t.Fatalf("got %v, want a %s failure", err, want)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatalf("the key is in the error: %v", err)
	}
	return f
}

func TestTextAndUsageFromTheFinalChunk(t *testing.T) {
	s, c := start(t, openaifake.Turn{Events: []openaifake.Event{
		{Text: "Hel"}, {Text: "lo 世界"}, {Finish: "stop"}, {Usage: &openaifake.Usage{Prompt: 120, Cached: 100, Completion: 7}}}})
	var got []string
	res, err := c.Stream(context.Background(), req(), func(s string) error { got = append(got, s); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "Hello 世界" || strings.Join(got, "") != res.Text || len(got) != 2 || res.Finish != FinishStop {
		t.Fatalf("text %q deltas %q finish %q", res.Text, got, res.Finish)
	}
	if want := (Usage{Input: 120, CachedInput: 100, Output: 7}); res.Usage != want {
		t.Fatalf("usage %+v", res.Usage)
	}
	if res.FirstEvent <= 0 || res.Total < res.FirstEvent {
		t.Fatalf("latencies %v %v", res.FirstEvent, res.Total)
	}
	r := s.Requests()[0]
	if r.Authorization != "Bearer "+testKey || !strings.Contains(string(r.Body), `"include_usage":true`) || r.ToolNames()[0] != "read" {
		t.Fatalf("request %s", r.Body)
	}
}

func TestMissingUsageIsEstimated(t *testing.T) {
	_, c := start(t, openaifake.Turn{Events: []openaifake.Event{{Text: "12345678"}, {Finish: "stop"}}})
	res, err := c.Stream(context.Background(), req(), nil)
	if err != nil || !res.Usage.Estimated || res.Usage.Output != 2 || res.Usage.Input == 0 {
		t.Fatalf("%+v %v", res.Usage, err)
	}
}

// Every split of the body and of the arguments must give the same call, including
// splits inside a character.
func TestSplitToolCallDeltas(t *testing.T) {
	args := `{"path":"é世🙂.go","n":1}`
	for size := 1; size <= 9; size++ {
		_, c := start(t, openaifake.Turn{WriteSize: size, Events: []openaifake.Event{
			{ToolCall: &openaifake.ToolCall{ID: "a", Name: "read", Arguments: args, SplitBytes: size}}, {Finish: "tool_calls"}}})
		res, err := c.Stream(context.Background(), req(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0] != (ToolCall{ID: "a", Name: "read", Arguments: args}) {
			t.Fatalf("size %d: %+v", size, res.ToolCalls)
		}
	}
}

func chunkWith(delta string) openaifake.Event {
	return openaifake.Event{Raw: `data: {"choices":[{"index":0,"delta":` + delta + `}]}` + "\n\n"}
}

func TestSplitTextIsShownInWholeCharacters(t *testing.T) {
	_, c := start(t, openaifake.Turn{Events: []openaifake.Event{
		chunkWith("{\"content\":\"a\xf0\x9f\"}"), chunkWith("{\"content\":\"\x99\x82b\"}"),
		chunkWith(`{"content":"\ud83d"}`), chunkWith(`{"content":"\ude42"}`), {Finish: "stop"}}})
	var got []string
	res, err := c.Stream(context.Background(), req(), func(s string) error {
		if !utf8.ValidString(s) || strings.ContainsRune(s, utf8.RuneError) {
			t.Errorf("delta %q", s)
		}
		got = append(got, s)
		return nil
	})
	if err != nil || res.Text != "a🙂b🙂" || strings.Join(got, "") != res.Text {
		t.Fatalf("%q %q %v", res.Text, got, err)
	}
}

func TestSeveralInterleavedToolCalls(t *testing.T) {
	_, c := start(t, openaifake.Turn{Events: []openaifake.Event{
		chunkWith(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"x","arguments":"{"}},{"index":1,"id":"b","function":{"name":"y","arguments":"{\"k\""}}]}`),
		chunkWith(`{"tool_calls":[{"index":1,"function":{"arguments":":1}"}}]}`),
		chunkWith(`{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}`),
		{Finish: "tool_calls"}}})
	res, err := c.Stream(context.Background(), req(), nil)
	if err != nil || len(res.ToolCalls) != 2 || res.ToolCalls[0].Arguments != "{}" || res.ToolCalls[1].Arguments != `{"k":1}` {
		t.Fatalf("%+v %v", res.ToolCalls, err)
	}
}

func TestEndpointVariants(t *testing.T) {
	_, c := start(t, openaifake.Turn{Events: []openaifake.Event{
		{Raw: ": keep-alive\r\n\r\n"},
		chunkWith(`{"role":"assistant","content":null,"reasoning_content":"think"}`),
		chunkWith(`{"tool_calls":[{"function":{"name":"read","arguments":{"path":"a"}}}]}`),
		{Raw: `data: {"choices":[{"delta":{},"finish_reason":"stop","usage":{"prompt_tokens":5,"completion_tokens":2,"cached_tokens":3}}]}` + "\n\n"}}})
	res, err := c.Stream(context.Background(), req(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reasoning != "think" || res.ReasoningField != "reasoning_content" || res.Usage != (Usage{Input: 5, CachedInput: 3, Output: 2}) {
		t.Fatalf("%+v", res)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].ID == "" || res.ToolCalls[0].Arguments != `{"path":"a"}` {
		t.Fatalf("%+v", res.ToolCalls)
	}
}

// A stream without its finish chunk is never an answer, however it ends.
func TestIncompleteStreamsFail(t *testing.T) {
	half := openaifake.Event{Text: "All done."}
	for name, tc := range map[string]struct {
		turn openaifake.Turn
		want Class
	}{
		"cut connection":  {openaifake.Turn{Events: []openaifake.Event{half}, Cut: true}, Network},
		"clean end":       {openaifake.Turn{Events: []openaifake.Event{half}, NoDone: true}, Protocol},
		"done, no finish": {openaifake.Turn{Events: []openaifake.Event{half}}, Protocol},
		"inside an event": {openaifake.Turn{Events: []openaifake.Event{half, {Raw: `data: {"choices":[{"del`}}, NoDone: true}, Protocol},
		"empty":           {openaifake.Turn{NoDone: true}, Protocol},
		"not JSON":        {openaifake.Turn{Events: []openaifake.Event{{Raw: "data: hello\n\n"}}}, Protocol},
		"unknown finish":  {openaifake.Turn{Events: []openaifake.Event{half, {Finish: "surprise"}}}, Protocol},
		"filtered":        {openaifake.Turn{Events: []openaifake.Event{half, {Finish: "content_filter"}}}, ContentFilter},
		"error chunk":     {openaifake.Turn{Events: []openaifake.Event{half, {Raw: `data: {"error":{"message":"busy","code":503}}` + "\n\n"}}}, Overloaded},
		"JSON body":       {openaifake.Turn{Headers: map[string]string{"Content-Type": "application/json"}, Events: []openaifake.Event{{Raw: "{}"}}}, Protocol},
	} {
		t.Run(name, func(t *testing.T) {
			_, c := start(t, tc.turn)
			res, err := c.Stream(context.Background(), req(), nil)
			wantClass(t, err, tc.want)
			if res == nil || !res.Usage.Estimated || res.Total == 0 {
				t.Fatalf("a failed call lost its usage row: %+v", res)
			}
		})
	}
}

func TestLengthFinishIsReported(t *testing.T) {
	_, c := start(t, openaifake.Turn{Events: []openaifake.Event{{Text: "cut sh"}, {Finish: "length"}}})
	if res, err := c.Stream(context.Background(), req(), nil); err != nil || res.Finish != FinishLength {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestHTTPFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   Class
	}{
		{401, `{"error":{"message":"Incorrect API key provided: ` + testKey + `"}}`, Auth},
		{402, `{"error":{"message":"no credit"}}`, Auth},
		{403, `{"error":{"message":"key ` + testKey + ` may not use m"}}`, Auth},
		{404, `{"error":{"message":"no such model"}}`, InvalidRequest},
		{400, `{"error":{"message":"bad","code":"context_length_exceeded"}}`, ContextOverflow},
		{400, `{"error":{"message":"bad","code":"content_filter"}}`, ContentFilter},
		{413, ``, PayloadTooLarge},
		{429, `{"error":{"message":"slow down"}}`, RateLimit},
		{502, `<html>bad gateway</html>`, Provider},
		{503, ``, Overloaded},
		{504, ``, Timeout},
		{302, ``, Protocol},
	} {
		s, c := start(t, openaifake.Turn{Status: tc.status, Body: tc.body, Headers: map[string]string{"Retry-After": "7", "Location": "http://127.0.0.1:1/"}})
		_, err := c.Stream(context.Background(), req(), nil)
		f := wantClass(t, err, tc.want)
		if f.Status != tc.status || f.RetryAfter != "7" || f.Message == "" {
			t.Errorf("%d: %+v", tc.status, f)
		}
		if n := len(s.Requests()); n != 1 {
			t.Errorf("%d: %d attempts, want exactly one", tc.status, n)
		}
	}
}

func TestBoundsAreTypedFailures(t *testing.T) {
	long := strings.Repeat("x", MaxLineBytes)
	_, c := start(t, openaifake.Turn{Events: []openaifake.Event{{Raw: "data: " + long + "\n\n"}}})
	_, err := c.Stream(context.Background(), req(), nil)
	wantClass(t, err, Protocol)

	big := openaifake.Event{Text: strings.Repeat("y", 900<<10)}
	_, c = start(t, openaifake.Turn{Events: []openaifake.Event{big, big, big, {Finish: "stop"}}})
	_, err = c.Stream(context.Background(), req(), nil)
	wantClass(t, err, Protocol)
}

func TestCancelClosesTheConnection(t *testing.T) {
	s, c := start(t, openaifake.Turn{Events: []openaifake.Event{{Text: "a"}}, Hold: true})
	ctx, cancel := context.WithCancel(context.Background())
	_, err := c.Stream(ctx, req(), func(string) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	select {
	case <-s.Gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream connection stayed open")
	}
}

func TestEmitErrorStopsTheReader(t *testing.T) {
	s, c := start(t, openaifake.Turn{Events: []openaifake.Event{{Text: "a"}}, Hold: true})
	stop := errors.New("stdout closed")
	if _, err := c.Stream(context.Background(), req(), func(string) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("got %v", err)
	}
	select {
	case <-s.Gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream connection stayed open")
	}
}

func TestSilenceTimesOut(t *testing.T) {
	for name, turn := range map[string]openaifake.Turn{
		"before the first event": {Hold: true},
		"in the middle":          {Events: []openaifake.Event{{Text: "a"}}, Hold: true},
	} {
		s, _ := start(t, turn)
		c, _ := New(Config{BaseURL: s.BaseURL(), FirstEvent: 100 * time.Millisecond, Idle: 100 * time.Millisecond})
		_, err := c.Stream(context.Background(), req(), nil)
		if f := wantClass(t, err, Timeout); f.Message == "" {
			t.Error(name)
		}
	}
}

// A host that holds the connection open after the answer must not turn it into a failure.
func TestHeldConnectionAfterFinishCompletes(t *testing.T) {
	usage := openaifake.Event{Usage: &openaifake.Usage{Prompt: 9, Completion: 1}}
	for name, events := range map[string][]openaifake.Event{
		"without usage": {{Text: "ok"}, {Finish: "stop"}},
		"with usage":    {{Text: "ok"}, {Finish: "stop"}, usage},
	} {
		_, c := start(t, openaifake.Turn{Events: events, Hold: true})
		res, err := c.Stream(context.Background(), req(), nil)
		if err != nil || res.Text != "ok" || res.Usage.Estimated != (name == "without usage") {
			t.Errorf("%s: %+v %v", name, res, err)
		}
	}
}

func TestUnreachableEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	c, _ := New(Config{BaseURL: base, APIKey: testKey})
	_, err := c.Stream(context.Background(), req(), nil)
	wantClass(t, err, Network)
}

func TestNewRefusesUnsafeConfig(t *testing.T) {
	for _, cfg := range []Config{
		{BaseURL: ""}, {BaseURL: "ftp://h/v1"}, {BaseURL: "https://u:p@h/v1"}, {BaseURL: "https://h/v1?key=x"},
		{BaseURL: "https://h/v1", APIKey: "a\r\nX-Other: b"},
	} {
		_, err := New(cfg)
		if err == nil {
			t.Errorf("%+v was accepted", cfg)
		} else if cfg.APIKey != "" && strings.Contains(err.Error(), cfg.APIKey) {
			t.Errorf("the error quotes the key")
		}
	}
}

// Every class has a hint, and every class is reachable from classify or the stream.
func TestClassesAreExhaustive(t *testing.T) {
	want := []Class{"rate_limit", "overloaded", "context_overflow", "payload_too_large", "invalid_request", "auth",
		"content_filter", "provider", "timeout", "network", "protocol"}
	got := Classes()
	if len(got) != len(want) {
		t.Fatalf("%d classes, want %d", len(got), len(want))
	}
	for i, c := range got {
		if c != want[i] {
			t.Errorf("class %d is %s, want %s", i, c, want[i])
		}
		if c.Hint() == "" {
			t.Errorf("%s has no hint", c)
		}
	}
	known := map[Class]bool{}
	for _, c := range got {
		known[c] = true
	}
	for status := 300; status < 600; status++ {
		if c := classify(status, apiError{}); !known[c] {
			t.Errorf("status %d gives %q", status, c)
		}
	}
}

func TestMessageWireForm(t *testing.T) {
	b, err := json.Marshal(Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "a", Name: "f", Arguments: "{}"}}, Reasoning: "r", ReasoningField: "reasoning_content"})
	if err != nil || !strings.Contains(string(b), `"content":null`) || !strings.Contains(string(b), `"reasoning_content":"r"`) {
		t.Fatalf("%s %v", b, err)
	}
	b, _ = json.Marshal(Message{Role: "assistant", Content: "x", Reasoning: "r", ReasoningField: "reasoning_content"})
	if strings.Contains(string(b), "reasoning") {
		t.Fatalf("reasoning went back without tool calls: %s", b)
	}
}
