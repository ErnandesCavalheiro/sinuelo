package events

import (
	"encoding/json"
	"testing"
)

func TestStorable(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":"plain","b":[1,null]}`: `{"a":"plain","b":[1,null]}`,
		`"a\u0000b"`:                 `"a\ufffdb"`,
		`{"k\u0000":1}`:              `{"k\ufffd":1}`,
		`"a\\u0000b"`:                `"a\\u0000b"`,  // a backslash, then the text u0000
		`"a\\\u0000b"`:               `"a\\\ufffdb"`, // a backslash, then NUL
		`"\u00e9\n\"\u003c"`:         `"\u00e9\n\"\u003c"`,
		`"\ud83d\ude00"`:             `"\ud83d\ude00"`, // a whole pair
		`"\ud83d"`:                   `"\ufffd"`,
		`"\ud83dx"`:                  `"\ufffdx"`,
		`"\ude00\ud83d"`:             `"\ufffd\ufffd"`,
		`"\ud83d\ud83d\ude00"`:       `"\ufffd\ud83d\ude00"`,
		`"\ud83d\u0000"`:             `"\ufffd\ufffd"`,
		"\"é\xff\xed\xa0\x80�\"":     `"é\ufffd\ufffd\ufffd\ufffd�"`,
		`"\u00`:                      `"\u00`, // not JSON: left for the caller to refuse
		`\`:                          `\`,
		``:                           ``,
	} {
		if got := string(Storable(json.RawMessage(in))); got != want {
			t.Errorf("Storable(%q) = %q, want %q", in, got, want)
		}
	}
}
