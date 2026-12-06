package mcpserver

import (
	"encoding/json"
	"sync"
)

// Per-session output accounting (WS-N1, byte-exact output accounting; PAR-CTX-05's
// per-session removed/delivered counts). One MCP connection records what its tool
// results actually cost on the wire and how many bytes of the source answer the
// delivery withheld before sending it. The counts are internal: OQ-N1 keeps the
// accounting off the wire (no result member, header or usage snapshot carries it)
// until a versioned contract exists, and they hold numbers only, never argument text
// or result content.
//
// What is counted, and what is not:
//
//   - Delivered is the JSON-encoded size of each tools/call result object the session
//     returned, measured after finish has added the content/structuredContent wrapper
//     and _meta, so the count covers that wrapper (dispatch.structured) as well as the
//     tool's text. It is the result member's bytes, not the whole JSON-RPC frame: the
//     frame's id/method members are transport framing and are bounded by the message
//     caps, not by a tool's declared budget. An isError tool result is delivered and
//     counted; a protocol error or an admission refusal delivered no result and is not.
//   - Removed is the source bytes an evidence projection withheld before delivery
//     (raw_bytes - projected_bytes of a reduced result). Bytes the tool's own output
//     ladder cut upstream are reported by output_budget and bounded by max_chars; the
//     unbudgeted original is retained behind the recovery handle and is not
//     observable at this boundary, so it is not counted here.
//   - Request arguments are not counted: they are admitted against the transient pool,
//     bounded by the argument schema and the 8 MiB framing cap, and already reported per
//     tool and client by recordUsage (usage.go); they are not delivered bytes. The
//     declared max_chars budget keeps its existing meaning (the tool's JSON result,
//     measured by toolbudget/groundbudget); the wrapper it does not measure is counted
//     here instead, and no truncation default changes (OQ-N1).

// ByteAccount is one session's output accounting: the wire bytes of the tool results
// it delivered, the source bytes those deliveries withheld, and the number of results
// both counts cover. It carries no text, so it can never surface an argument or a
// result's content.
type ByteAccount struct {
	// Delivered is the encoded size of every tools/call result object returned.
	Delivered int64
	// Removed is the source bytes the evidence projection withheld.
	Removed int64
	// Results is how many delivered results both counts cover.
	Results int64
}

// sessionBytes is a session's ByteAccount behind its own lock, so recording a result
// never contends on the session's negotiation/resolution mutex. It holds three
// integers, never argument or result bytes.
type sessionBytes struct {
	mu   sync.Mutex
	acct ByteAccount
}

func (b *sessionBytes) add(delivered, removed int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.acct.Delivered += delivered
	b.acct.Removed += removed
	b.acct.Results++
}

func (b *sessionBytes) snapshot() ByteAccount {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.acct
}

// OutputBytes reports the session's delivered/removed byte counts. It is the
// readback the WS-N1 acceptance names; the values stay off the wire (OQ-N1). The
// session is one MCP connection: one streamable HTTP session, or one stdio process.
func (s *Session) OutputBytes() ByteAccount { return s.bytes.snapshot() }

// SessionID is the connection id the evidence delivery audits for this session ("" on
// a connection without delivery, or one that has not been given an id). It names the
// unit the OutputBytes counters belong to, so a caller reading them can tell one
// session's account from another's.
func (s *Session) SessionID() string {
	switch d := s.srv.opts.Delivery.(type) {
	case interface{ SessionKey() string }:
		return d.SessionKey()
	}
	return ""
}

// recordResult accounts one tool result the session delivered. It encodes the result
// the same way the transports do and counts the bytes rather than buffering them, so
// the number is the result object's exact wire size: the application/json reply encodes
// with json.Encoder (one trailing newline, framing, is subtracted); the SSE reply
// encodes with json.Marshal (no newline). Recording allocates only the encoder's
// scratch buffer, never a copy of the result. A result the encoder rejects was never
// delivered, so it adds nothing.
func (s *Session) recordResult(res map[string]any) {
	delivered, err := encodedSize(res)
	if err != nil {
		return
	}
	s.bytes.add(delivered, withheldBytes(res))
}

// encodedSize is the byte size of res as the transports encode it: json.Encoder's
// output less its one framing newline.
func encodedSize(res map[string]any) (int64, error) {
	var n countingWriter
	if err := json.NewEncoder(&n).Encode(res); err != nil {
		return 0, err
	}
	// Encode terminates the value with one newline; the SSE path's json.Marshal has
	// none, so the newline is transport framing, not result bytes.
	if n > 0 {
		n--
	}
	return int64(n), nil
}

// countingWriter counts what is written to it and discards the bytes.
type countingWriter int64

func (w *countingWriter) Write(p []byte) (int, error) {
	*w += countingWriter(len(p))
	return len(p), nil
}

// withheldBytes is how many source bytes the result's evidence envelope says the
// delivery withheld: raw_bytes less projected_bytes of a reduced result, zero when the
// result was not reduced or carries no evidence envelope.
func withheldBytes(res map[string]any) int64 {
	meta, _ := res["_meta"].(map[string]any)
	ev, _ := meta["xmustard/evidence"].(map[string]any)
	raw, rawOK := numericInt(ev["raw_bytes"])
	projected, projectedOK := numericInt(ev["projected_bytes"])
	if !rawOK || !projectedOK || raw <= projected {
		return 0
	}
	return raw - projected
}

// numericInt reads an integer the evidence envelope carries as an int, int64 or
// float64 (meta is built in-process, so the narrower types are the realistic ones).
func numericInt(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	}
	return 0, false
}
