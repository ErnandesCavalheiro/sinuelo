package events

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

const replacement = `\ufffd`

// Storable returns raw with the text that Postgres refuses in jsonb replaced
// by U+FFFD: the NUL character (\u0000), half of a surrogate pair, and bytes
// that are not UTF-8. All three pass json.Valid. Refusing them instead would
// lose the result of a call that already happened.
//
// raw must be valid JSON; anything else comes back still invalid.
func Storable(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte(`\u`)) && utf8.Valid(raw) {
		return raw
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); {
		switch c := raw[i]; {
		case c == '\\' && i+1 < len(raw) && raw[i+1] != 'u':
			out = append(out, raw[i:i+2]...) // \\ included, so \\u0000 stays
			i += 2
		case c == '\\':
			r, ok := unicodeEscape(raw[i:])
			if !ok { // not JSON
				out = append(out, c)
				i++
				continue
			}
			n := 6
			if utf16.IsSurrogate(r) {
				if low, ok := unicodeEscape(raw[i+6:]); ok && utf16.DecodeRune(r, low) != utf8.RuneError {
					n = 12
				} else {
					r = 0
				}
			}
			if r == 0 {
				out = append(out, replacement...)
			} else {
				out = append(out, raw[i:i+n]...)
			}
			i += n
		case c < utf8.RuneSelf:
			out = append(out, c)
			i++
		default:
			r, n := utf8.DecodeRune(raw[i:])
			if r == utf8.RuneError && n == 1 {
				out = append(out, replacement...)
			} else {
				out = append(out, raw[i:i+n]...)
			}
			i += n
		}
	}
	return out
}

// unicodeEscape reads the \uXXXX that b starts with.
func unicodeEscape(b []byte) (rune, bool) {
	if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
		return 0, false
	}
	n, err := strconv.ParseUint(string(b[2:6]), 16, 16)
	return rune(n), err == nil
}
