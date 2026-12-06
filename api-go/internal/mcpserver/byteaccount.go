package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"unicode/utf8"
)

// Per-session output accounting (WS-N1, byte-exact output accounting; PAR-CTX-05's
// per-session removed/delivered counts). One MCP connection records what its results
// actually cost on the wire and how many bytes of the source answer the delivery
// withheld before sending it. The counts are internal: OQ-N1 keeps the accounting off
// the wire (no result member, header, log line or usage snapshot carries it) until a
// versioned contract exists, and they hold numbers only, never argument text or result
// content. They are in memory only, for the session's lifetime: nothing persists or
// reports them, and they end with the connection (a stdio process exit, or a Streamable
// HTTP session's DELETE, eviction or idle timeout). A persisting readback is the
// remaining part of PAR-CTX-05.
//
// What is counted, and what is not:
//
//   - Delivered is the JSON-encoded size of each tools/call result object, measured
//     after finish has added the content/structuredContent wrapper and _meta, so the
//     count covers that wrapper (dispatch.structured) as well as the tool's text; and
//     of each resources/read result object (the docs resource, standing memory, the
//     promoted-title index, an evidence page or an evidence search). It is the result
//     member's bytes, not the whole JSON-RPC frame: the frame's id/method members are
//     transport framing and are bounded by the message caps, not by a tool's declared
//     budget. An isError tool result is delivered and counted; a protocol error or an
//     admission refusal delivered no result and is not.
//   - The boundary is the session, not the socket. A result the session produced for a
//     request the transport then drops (the client cancelled before the SSE reply was
//     sent, or the write failed) is still counted: the account measures what the server
//     produced for the connection, not what the peer read.
//   - Removed is the source bytes an evidence projection withheld before delivery
//     (raw_bytes - projected_bytes of a reduced result that carries the evidence
//     envelope). Paging an original back through resources/read is counted as Delivered
//     and is not netted against Removed, so an expansion stays visible. Bytes the
//     tool's own output ladder cut upstream are reported by output_budget and bounded
//     by max_chars; the unbudgeted original is retained behind the recovery handle and
//     is not observable at this boundary, so it is not counted here.
//   - Request arguments are not counted: they are admitted against the transient pool,
//     bounded by the argument schema and the 8 MiB framing cap, and already reported per
//     tool and client by recordUsage (usage.go); they are not delivered bytes. The
//     declared max_chars budget keeps its existing meaning (the tool's JSON result,
//     measured by toolbudget/groundbudget); the wrapper it does not measure is counted
//     here instead, and no truncation default changes (OQ-N1).

// ByteAccount is one session's output accounting: the wire bytes of the results it
// delivered, the source bytes those deliveries withheld, and the number of results
// both counts cover. It carries no text, so it can never surface an argument or a
// result's content.
type ByteAccount struct {
	// Delivered is the encoded size of every tools/call and resources/read result
	// object returned.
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
// readback the WS-N1 acceptance names; the values stay off the wire (OQ-N1).
func (s *Session) OutputBytes() ByteAccount { return s.bytes.snapshot() }

// SessionID names the connection the OutputBytes account belongs to: the transport's
// session id when it has one (a Streamable HTTP session's Mcp-Session-Id, set at
// construction), else the evidence delivery's connection id (a stdio process), else ""
// on a connection with neither. It is what lets a caller tell one session's account
// from another's.
func (s *Session) SessionID() string {
	if s.connID != "" {
		return s.connID
	}
	switch d := s.srv.opts.Delivery.(type) {
	case interface{ SessionKey() string }:
		return d.SessionKey()
	}
	return ""
}

// recordResult accounts one result the session delivered. It encodes the result the
// same way the transports do and counts the bytes rather than buffering them, so the
// number is the result object's exact wire size: the application/json reply encodes
// with json.Encoder (one trailing newline, framing, is subtracted); the SSE reply
// encodes with json.Marshal (no newline). encoding/json still builds the whole value in
// its internal buffer and writes it once, so counting does not avoid that buffer; it is
// reserved against the transient pool (ReserveReply) before it is allocated, like every
// other reply copy. The reserve is twice the estimated final size: the encoder's
// bytes.Buffer grows by doubling, so its transient retentions can reach that much, the
// same allowance structured takes for its splice. A result past what twice its size
// fits reserves its final size once instead, and one that cannot fit even that is not
// counted — the count is then skipped, never made into an unadmitted copy, and the
// result the client is owed is neither refused nor altered. A result the encoder
// rejects was never delivered, so it adds nothing.
func (s *Session) recordResult(ctx context.Context, res map[string]any) {
	need := encodeReservation(res)
	if err := ReserveReply(ctx, 2*need); err != nil {
		if err := ReserveReply(ctx, need); err != nil {
			return // the pool cannot admit the counting buffer: leave the result untouched
		}
	}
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

// Allowances for the encoded framing around the values encodeReservation measures:
// each content or contents item, the structuredContent and _meta members, and the
// result object. They are upper bounds, so the reservation covers the encoder's buffer.
const (
	contentItemOverhead      = 40  // {"type":"text","text":""},
	resourceItemOverhead     = 128 // {"uri":"","mimeType":"","text":""},
	structuredMemberOverhead = 24  // "structuredContent":,
	metaMemberOverhead       = 12  // "_meta":
	resultFramingOverhead    = 64  // {"content":[],"isError":false}
)

// encodeReservation is a cheap upper bound on the encoded size of res, used to reserve
// the encoder's scratch buffer before encoding allocates it. It never allocates a copy
// of the large result members: content and contents text is measured in place with its
// JSON escaping, the structuredContent (already valid, already compact JSON) by the
// characters the encoder escapes in it, and _meta (small: ids, counters, norms) by
// marshaling just that. Any other top-level member (none today, but a shape must stay
// covered if the result grows one) is measured by marshaling it, so the bound is never
// under the encoded size.
func encodeReservation(res map[string]any) int {
	n := resultFramingOverhead
	for name, v := range res {
		switch name {
		case "content":
			if content, ok := v.([]map[string]any); ok {
				for _, c := range content {
					n += contentItemOverhead
					if s, ok := c["text"].(string); ok {
						n += escapedTextLen(s)
					}
				}
				continue
			}
		case "contents":
			if contents, ok := v.([]map[string]any); ok {
				for _, c := range contents {
					n += resourceItemOverhead
					for _, field := range [...]string{"uri", "mimeType", "text", "blob"} {
						if s, ok := c[field].(string); ok {
							n += escapedTextLen(s)
						}
					}
				}
				continue
			}
		case "structuredContent":
			if b, ok := v.(json.RawMessage); ok {
				n += escapedJSONLen(b) + structuredMemberOverhead
				continue
			}
		case "_meta":
			if meta, ok := v.(map[string]any); ok {
				if b, err := json.Marshal(meta); err == nil { // small: ids, counters, norms
					n += len(b) + metaMemberOverhead
				}
				continue
			}
		case "isError":
			if _, ok := v.(bool); ok {
				continue // a bool is covered by the framing allowance
			}
		}
		// an unrecognized member's shape: measure the value itself (small by design)
		if b, err := json.Marshal(v); err == nil {
			n += len(b) + metaMemberOverhead
		}
	}
	return n
}

// escapedTextLen bounds the encoded length of s as a JSON string with the default HTML
// escaping: 5 extra bytes for each byte the encoder rewrites (a quote, a backslash, a
// control character, <, >, &, U+2028 or U+2029), and, for a string that is not valid
// UTF-8, the replacement of every invalid byte by a six-byte \ufffd.
func escapedTextLen(s string) int {
	n := len(s)
	for i := 0; i < len(s); i++ {
		if c := s[i]; c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' || c < 0x20 {
			n += 5
		}
	}
	n += 5 * (strings.Count(s, "\u2028") + strings.Count(s, "\u2029"))
	if !utf8.ValidString(s) {
		n += 5 * len(s)
	}
	return n
}

// escapedJSONLen bounds the encoded length of already-valid JSON text (a json.RawMessage
// the encoder re-compacts): only the characters appendCompact escapes in it, <, >, &,
// U+2028 and U+2029, can grow it. It scans in place rather than taking a string copy.
func escapedJSONLen(b []byte) int {
	n := len(b)
	for _, c := range b {
		if c == '<' || c == '>' || c == '&' {
			n += 5
		}
	}
	n += 5 * (bytes.Count(b, []byte("\u2028")) + bytes.Count(b, []byte("\u2029")))
	return n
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
