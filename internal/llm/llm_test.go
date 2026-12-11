package llm

import "testing"

func TestErrorMessagesAreShort(t *testing.T) {
	cases := map[*Error]string{
		{Provider: "anthropic", Code: "network_error", Message: `Post "http://127.0.0.1:8199/v1/messages": dial tcp 127.0.0.1:8199: connectex: No connection could be made because the target machine actively refused it.`}: "can't reach anthropic: connection refused (127.0.0.1:8199)",
		{Provider: "openai", Code: "network_error", Message: `Post "https://api.openai.com/v1/chat/completions": context deadline exceeded`}:                                                                                 "can't reach openai: timed out",
		{Provider: "anthropic", Status: 529, Code: "overloaded", Message: "Overloaded"}:                                                                                                                                      "anthropic returned 529 overloaded: Overloaded",
	}
	for e, want := range cases {
		if got := e.Error(); got != want {
			t.Errorf("got %q\nwant %q", got, want)
		}
	}
}
