package modelrelay

import (
	"bytes"
	"errors"
	"strconv"
	"unicode/utf8"
)

// Endpoints that stream token by token can cut a character in two: the halves arrive as
// raw bytes of two chunks, or as the two \u escapes of a surrogate pair. encoding/json
// turns each half into U+FFFD, which would silently corrupt a file edit, so deltas are
// decoded to bytes here and the halves joined once both have arrived.

var errNotString = errors.New("not a JSON string")

// decodeText decodes a JSON string token to bytes and keeps invalid UTF-8 as it is. A
// lone surrogate escape becomes its three-byte form, which joinSurrogates pairs up.
// null and an absent value decode to nothing.
func decodeText(raw []byte) ([]byte, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, errNotString
	}
	raw = raw[1 : len(raw)-1]
	if bytes.IndexByte(raw, '\\') < 0 {
		return raw, nil
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			out = append(out, raw[i])
			continue
		}
		i++
		if i >= len(raw) {
			return nil, errNotString
		}
		switch raw[i] {
		case 'n':
			out = append(out, '\n')
		case 't':
			out = append(out, '\t')
		case 'r':
			out = append(out, '\r')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'u':
			if i+4 >= len(raw) {
				return nil, errNotString
			}
			v, err := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
			if err != nil {
				return nil, errNotString
			}
			i += 4
			if v >= 0xD800 && v <= 0xDFFF {
				out = append(out, 0xE0|byte(v>>12), 0x80|byte(v>>6)&0xBF, 0x80|byte(v)&0xBF)
			} else {
				out = utf8.AppendRune(out, rune(v))
			}
		default:
			out = append(out, raw[i])
		}
	}
	return out, nil
}

func isHigh(b []byte) bool { return len(b) >= 3 && b[0] == 0xED && b[1]&0xF0 == 0xA0 }
func isLow(b []byte) bool  { return len(b) >= 3 && b[0] == 0xED && b[1]&0xF0 == 0xB0 }

// joinSurrogates replaces each surrogate pair in three-byte form by its character.
func joinSurrogates(b []byte) []byte {
	if bytes.IndexByte(b, 0xED) < 0 {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); {
		if isHigh(b[i:]) && isLow(b[i+3:]) {
			unit := func(p []byte) rune { return rune(p[0]&0x0F)<<12 | rune(p[1]&0x3F)<<6 | rune(p[2]&0x3F) }
			out = utf8.AppendRune(out, 0x10000+(unit(b[i:])-0xD800)<<10+(unit(b[i+3:])-0xDC00))
			i += 6
			continue
		}
		out = append(out, b[i])
		i++
	}
	return out
}

// wholeText returns how many leading bytes of b can be shown now: everything but a
// trailing half character that the next delta may complete.
func wholeText(b []byte) int {
	n := len(b)
	for back := 1; back < utf8.UTFMax && back <= n; back++ {
		if utf8.RuneStart(b[n-back]) {
			if !utf8.FullRune(b[n-back:]) {
				n -= back
			}
			break
		}
	}
	if n >= 3 && isHigh(b[n-3:n]) {
		n -= 3
	}
	return n
}
