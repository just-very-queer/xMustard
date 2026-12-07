package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"xmustard/api-go/internal/budget"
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
	// an admission refusal (the request does not fit its ledger) is a JSON-RPC error
	// raised before any result exists: nothing may be counted for it
	ctx := budget.WithScope(t.Context(), budget.NewScope(budget.NewByteBudget(1)))
	res, rerr := s.Handle(ctx, "tools/call", params)
	if rerr == nil || res != nil {
		t.Fatalf("a 1-byte ledger must refuse the call: %v %v", res, rerr)
	}
	if got := s.OutputBytes(); got != (ByteAccount{}) {
		t.Fatalf("an admission refusal was counted: %+v", got)
	}
	// a tool error is a delivered result
	api.handle = func(Request) *APIResponse {
		return &APIResponse{Status: http.StatusBadRequest, Body: `{"error":"bad"}`}
	}
	tres, rerr := call(t, s, "search", map[string]any{"workspace_id": "ws", "q": "q"})
	if rerr != nil || tres["isError"] != true {
		t.Fatalf("want an isError result: %v %v", tres, rerr)
	}
	got := s.OutputBytes()
	if got.Results != 1 || got.Delivered != deliveredSize(t, tres) {
		t.Fatalf("an isError result was not counted exactly: %+v", got)
	}
}

// A resources/read result is delivered bytes too: it is the paged expansion of what a
// reduced tool result withheld, so the session's account covers it.
func TestOutputBytesCountsResourceReads(t *testing.T) {
	api := &fakeAPI{}
	s := newSession(t, api, Options{}, nil, LatestProtocolVersion)
	res, rerr := s.Handle(t.Context(), "resources/read", json.RawMessage(`{"uri":"`+DocsURI+`"}`))
	if rerr != nil {
		t.Fatal(rerr)
	}
	got := s.OutputBytes()
	if got.Results != 1 || got.Delivered != deliveredSize(t, res.(map[string]any)) {
		t.Fatalf("a resource read was not counted exactly: %+v", got)
	}
	// a resource-not-found error delivered no result
	if _, rerr := s.Handle(t.Context(), "resources/read", json.RawMessage(`{"uri":"xmustard://docs/nope"}`)); rerr == nil {
		t.Fatal("an unknown doc must be a resource-not-found error")
	}
	if got := s.OutputBytes(); got.Results != 1 {
		t.Fatalf("an errored resource read was counted: %+v", got)
	}
}

// Counting a result reserves the encoder's buffer against the request ledger first. A
// ledger that cannot admit it skips the count and leaves the result untouched, rather
// than allocating unreserved or refusing a result the client is owed.
func TestOutputBytesSkipsWhenTheCountCannotBeAdmitted(t *testing.T) {
	api := &fakeAPI{}
	s := newSession(t, api, Options{}, nil, LatestProtocolVersion)
	res := TextResult(strings.Repeat("x", 1024), false)
	ctx := budget.WithScope(t.Context(), budget.NewScope(budget.NewByteBudget(1)))
	s.recordResult(ctx, res)
	if got := s.OutputBytes(); got != (ByteAccount{}) {
		t.Fatalf("an unadmitted count was recorded: %+v", got)
	}
	if text(res) != strings.Repeat("x", 1024) {
		t.Fatal("the result was altered by a refused count")
	}
}

// Counting a result reserves the encoder's buffer against the request ledger before it
// is allocated, exactly like the reply's other copies, so an admitted result's count is
// never an unadmitted copy. The measurement: a ledger's peak covers twice the count's
// estimated need (the encoder's buffer doubles as it grows), the count is recorded, and a
// ledger with no room skips the count instead of allocating unreserved.
func TestOutputBytesReservesTheCountingBuffer(t *testing.T) {
	s := New(Options{Backend: &fakeAPI{}, Getenv: noEnv}).NewSession(nil)
	res := TextResult(strings.Repeat("<a>&", 1<<16), false) // ~256 KiB text, escaping-heavy
	need := encodeReservation(res)

	b := budget.NewByteBudget(0)
	scope := budget.NewScope(b)
	s.recordResult(budget.WithScope(t.Context(), scope), res)
	if got := s.OutputBytes(); got.Results != 1 {
		t.Fatalf("an admitted count was skipped: %+v", got)
	}
	if got := b.Peak(); got < 2*int64(need) {
		t.Fatalf("peak reservation %d is under the count's need %d", got, 2*int64(need))
	}

	// a ledger with no room skips the count rather than allocating an unadmitted copy
	before := s.OutputBytes()
	empty := budget.NewScope(budget.NewByteBudget(1))
	s.recordResult(budget.WithScope(t.Context(), empty), res)
	if got := s.OutputBytes(); got != before {
		t.Fatalf("an unadmitted count moved the account: %+v, want %+v", got, before)
	}
}

// SessionID names the transport's connection id when it has one (a Streamable HTTP
// session), and falls back to the evidence delivery's id otherwise (stdio, tests).
func TestSessionIDPrefersTheTransportID(t *testing.T) {
	if got := New(Options{Backend: &fakeAPI{}, Getenv: noEnv}).namedSession(nil, "sid-1").SessionID(); got != "sid-1" {
		t.Fatalf("transport id = %q, want sid-1", got)
	}
	ev := NewEvidence(&fakeAPI{}, nil)
	if got := New(Options{Backend: &fakeAPI{}, Delivery: ev, Getenv: noEnv}).NewSession(nil).SessionID(); got != ev.SessionID {
		t.Fatalf("delivery fallback id = %q, want %q", got, ev.SessionID)
	}
	if got := New(Options{Backend: &fakeAPI{}, Getenv: noEnv}).NewSession(nil).SessionID(); got != "" {
		t.Fatalf("a session with no transport or delivery id = %q, want empty", got)
	}
}

// The reservation taken before encoding must cover what the encoder allocates, or the
// counting buffer would be an unadmitted copy of the result. It is checked against the
// real encoded size across escaping-heavy and non-UTF-8 inputs, the structuredContent
// splice and a resources/read page.
func TestEncodeReservationCoversTheEncodedSize(t *testing.T) {
	texts := []string{
		"",
		"plain text",
		`quote " backslash \ tab	 nl` + "\n" + "cr\r",
		"<script>&amp;</script>",
		"\u2028\u2029",
		"\xff\xfe invalid utf8",
		strings.Repeat("\x00", 100),
		strings.Repeat("<>&\"\\", 1000),
	}
	for _, text := range texts {
		q, _ := json.Marshal(text)
		res := TextResult(text, false)
		res["structuredContent"] = json.RawMessage(`{"a":` + string(q) + `}`)
		res["_meta"] = map[string]any{"xmustard/workspace": map[string]any{"workspace_id": "ws"}, "n": 1}
		assertReservationCovers(t, res)
	}
	page := map[string]any{
		"contents": []map[string]any{{"uri": "xmustard://evidence/H?offset=0", "mimeType": "application/octet-stream",
			"blob": strings.Repeat("A", 4096)}},
		"_meta": map[string]any{"xmustard/page": map[string]any{"handle": "H", "total_bytes": 9000}},
	}
	assertReservationCovers(t, page)
	// a member the estimator does not special-case is measured by marshaling it, so a
	// new result shape cannot silently under-reserve
	assertReservationCovers(t, map[string]any{
		"content": []map[string]any{{"type": "text", "text": "<x>&"}},
		"extra":   map[string]any{"k": strings.Repeat("<y>&", 500)},
	})
}

func assertReservationCovers(t *testing.T, res map[string]any) {
	t.Helper()
	var n countingWriter
	if err := json.NewEncoder(&n).Encode(res); err != nil {
		t.Fatal(err)
	}
	if est, real := int64(encodeReservation(res)), int64(n)-1; est < real {
		t.Fatalf("reservation %d is under the encoded %d: the counting buffer would be unadmitted", est, real)
	}
}

// BenchmarkRecordResult64KiB records the cost of counting a result: the plan's
// acceptance asks for a measurement before any memory claim. Measured on Linux/amd64
// it is 12 allocations and under 512 B retained per call, with the encoder's buffer
// (twice the result size) the transient reservation.
func BenchmarkRecordResult64KiB(b *testing.B) {
	s := New(Options{Backend: &fakeAPI{}, Getenv: noEnv}).NewSession(nil)
	res := TextResult(strings.Repeat("abcde", (64<<10)/5), false)
	b.ReportAllocs()
	b.SetBytes(int64(encodeReservation(res)))
	for b.Loop() {
		s.recordResult(b.Context(), res)
	}
}

// A Streamable HTTP session reports the Mcp-Session-Id its client sends, not the
// evidence connection id, so an account can be matched to the session on the wire.
func TestStreamableSessionIDIsTheHeaderID(t *testing.T) {
	h := NewStreamableHTTP(HTTPOptions{
		Open: func(*http.Request) (*Server, error) {
			ev := NewEvidence(&fakeAPI{}, nil)
			return New(Options{Backend: &fakeAPI{}, Delivery: ev, Resources: ev, Getenv: noEnv}), nil
		},
		Owner: func(*http.Request) string { return "o" },
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	p := &httpPeer{t: t, url: srv.URL, owner: "o", accept: "application/json"}
	p.initialize(nil)
	h.mu.Lock()
	hs := h.sessions[p.sid]
	h.mu.Unlock()
	if hs == nil {
		t.Fatalf("no session stored for %q", p.sid)
	}
	if got := hs.sess.SessionID(); got != p.sid {
		t.Fatalf("session id = %q, want the Mcp-Session-Id %q", got, p.sid)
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
