package mcpserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// WS-N1 (byte-exact output accounting): the per-session delivered/removed counters
// survive readback, count the encoded wrapper exactly, accumulate across results, and
// carry no argument text or secret.

// deliveredSize is the encoded size of a result object, the wire bytes the session
// counts: json.Marshal's output, which is what the SSE transport sends and the
// json.Encoder path sends less its framing newline.
func deliveredSize(t *testing.T, res map[string]any) int64 {
	t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	return int64(len(b))
}

func TestOutputBytesCountsEncodedResultsAndSurvivesReadback(t *testing.T) {
	api := &fakeAPI{handle: func(Request) *APIResponse {
		return &APIResponse{Status: http.StatusOK, Body: `{"hits":[]}`}
	}}
	s := newSession(t, api, Options{}, nil, LatestProtocolVersion)
	if got := s.OutputBytes(); got != (ByteAccount{}) {
		t.Fatalf("a fresh session has no accounting: %+v", got)
	}
	first, rerr := call(t, s, "search", map[string]any{"workspace_id": "ws", "q": "alpha"})
	if rerr != nil {
		t.Fatal(rerr)
	}
	want := ByteAccount{Delivered: deliveredSize(t, first), Results: 1}
	if got := s.OutputBytes(); got != want {
		t.Fatalf("readback after one call = %+v, want %+v", got, want)
	}
	second, rerr := call(t, s, "search", map[string]any{"workspace_id": "ws", "q": "beta"})
	if rerr != nil {
		t.Fatal(rerr)
	}
	// The counters accumulate rather than reporting only the latest result. Both
	// results carry the same body, but a differing argument changes the request only,
	// not the delivered bytes: what matters is that both are counted once.
	want.Delivered += deliveredSize(t, second)
	want.Results++
	if got := s.OutputBytes(); got != want {
		t.Fatalf("readback after two calls = %+v, want %+v", got, want)
	}
}

// The count covers the content wrapper finish adds (the text block and _meta), not
// just the tool's text: the encoded result is larger than its text block.
func TestOutputBytesCountsTheResultWrapper(t *testing.T) {
	api := &fakeAPI{handle: func(Request) *APIResponse {
		return &APIResponse{Status: http.StatusOK, Body: `{"hits":[]}`}
	}}
	s := newSession(t, api, Options{}, nil, LatestProtocolVersion)
	res, rerr := call(t, s, "search", map[string]any{"workspace_id": "ws", "q": "q"})
	if rerr != nil {
		t.Fatal(rerr)
	}
	textLen := int64(len(text(res)))
	got := s.OutputBytes().Delivered
	if got <= textLen {
		t.Fatalf("delivered %d bytes for a %d-byte text: the wrapper is not counted", got, textLen)
	}
	if got != deliveredSize(t, res) {
		t.Fatalf("delivered %d bytes for a %d-byte encoded result", got, deliveredSize(t, res))
	}
}

// A reduced evidence result reports the source bytes its projection withheld
// (raw_bytes - projected_bytes); a result delivered in full withholds none.
func TestOutputBytesCountsWithheldSourceBytes(t *testing.T) {
	const raw, projected = 300000, 11
	api := &fakeAPI{handle: func(r Request) *APIResponse {
		if r.Headers[DeliveryHeader] != DeliveryVersion {
			return &APIResponse{Status: http.StatusOK, Body: `{"hits":[]}`}
		}
		body, _ := json.Marshal(map[string]any{
			"tool": "search", "status": 200, "reduced": true, "projection": `{"hits":[]}`,
			"handle": "xm1.H", "resource_uri": ResourceScheme + "xm1.H",
			"raw_bytes": raw, "projected_bytes": projected,
		})
		return &APIResponse{Status: http.StatusOK, Header: http.Header{DeliveryHeader: {DeliveryVersion}}, Body: string(body)}
	}}
	ev := NewEvidence(api, nil)
	s := newSession(t, api, Options{Delivery: ev, Resources: ev}, nil, LatestProtocolVersion)
	res, rerr := call(t, s, "search", map[string]any{"workspace_id": "ws", "q": "q"})
	if rerr != nil {
		t.Fatal(rerr)
	}
	if s.SessionID() != ev.SessionID || s.SessionID() == "" {
		t.Fatalf("session id %q does not name the evidence connection %q", s.SessionID(), ev.SessionID)
	}
	got := s.OutputBytes()
	if got.Removed != raw-projected {
		t.Fatalf("removed = %d, want %d", got.Removed, raw-projected)
	}
	if got.Delivered != deliveredSize(t, res) || got.Results != 1 {
		t.Fatalf("delivered/accounting = %+v for a %d-byte result", got, deliveredSize(t, res))
	}
}

// A protocol error and an admission refusal deliver no result, so they add nothing;
// an isError tool result is delivered and is counted like any other.
func TestOutputBytesIgnoresUndeliveredResults(t *testing.T) {
	api := &fakeAPI{}
	s := newSession(t, api, Options{}, nil, LatestProtocolVersion)
	// unknown tool: a JSON-RPC error, no tool result
	params, _ := json.Marshal(map[string]any{"name": "nope", "arguments": map[string]any{}})
	if _, rerr := s.Handle(t.Context(), "tools/call", params); rerr == nil {
		t.Fatal("unknown tool must be a protocol error")
	}
	if got := s.OutputBytes(); got != (ByteAccount{}) {
		t.Fatalf("a protocol error was counted: %+v", got)
	}
	// a tool error is a delivered result
	api.handle = func(Request) *APIResponse {
		return &APIResponse{Status: http.StatusBadRequest, Body: `{"error":"bad"}`}
	}
	res, rerr := call(t, s, "search", map[string]any{"workspace_id": "ws", "q": "q"})
	if rerr != nil || res["isError"] != true {
		t.Fatalf("want an isError result: %v %v", res, rerr)
	}
	got := s.OutputBytes()
	if got.Results != 1 || got.Delivered != deliveredSize(t, res) {
		t.Fatalf("an isError result was not counted exactly: %+v", got)
	}
}

// The accounting carries numbers only: a secret-looking argument and result text never
// surfaces in it, so it can be exposed internally without leaking caller input.
func TestOutputBytesNeverCarriesArgumentsOrSecrets(t *testing.T) {
	const secret = "sk-live-0123456789abcdef"
	api := &fakeAPI{handle: func(Request) *APIResponse {
		return &APIResponse{Status: http.StatusOK, Body: `{"echo":"` + secret + `"}`}
	}}
	s := newSession(t, api, Options{}, nil, LatestProtocolVersion)
	if _, rerr := call(t, s, "search", map[string]any{"workspace_id": "ws", "q": secret}); rerr != nil {
		t.Fatal(rerr)
	}
	b, err := json.Marshal(s.OutputBytes())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), secret) || strings.Contains(string(b), "echo") {
		t.Fatalf("the accounting carries argument or result text: %s", b)
	}
	var members map[string]any
	if err := json.Unmarshal(b, &members); err != nil {
		t.Fatal(err)
	}
	if len(members) != 3 {
		t.Fatalf("the accounting must carry exactly its three counters, got %v", members)
	}
	for name, v := range members {
		if _, ok := v.(float64); !ok {
			t.Fatalf("%s is not a number: %T", name, v)
		}
	}
}
