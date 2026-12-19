package llm

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

// complete sends one request to a fake Messages API and returns what it received.
func complete(t *testing.T, req Request) (body struct {
	System   []map[string]any `json:"system"`
	Messages []struct {
		Role    string           `json:"role"`
		Content []map[string]any `json:"content"`
	} `json:"messages"`
}, resp *Response) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
			"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,
			"usage":{"input_tokens":10,"cache_read_input_tokens":20000,"cache_creation_input_tokens":1000,"output_tokens":100}}`)
	}))
	defer srv.Close()
	resp, err := NewAnthropic("test-key", srv.URL).Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return body, resp
}

func TestAnthropicCachesTheConversation(t *testing.T) {
	tools := []ToolDef{{Name: "look", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)}}
	call := func(id string) json.RawMessage {
		return json.RawMessage(`{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"look","input":{}}]}`)
	}
	body, resp := complete(t, Request{Model: "claude-opus-5-5", System: "Be brief.", Tools: tools, Turns: []Turn{
		{Role: TurnUser, Text: "Look twice"},
		{Role: TurnAssistant, Native: call("a")},
		{Role: TurnToolResults, Results: []ToolResult{{CallID: "a", Content: "first"}}},
		{Role: TurnAssistant, Native: call("b")},
		{Role: TurnToolResults, Results: []ToolResult{{CallID: "b", Content: "second"}, {CallID: "c", Content: "third"}}},
	}})

	if body.System[0]["cache_control"] == nil {
		t.Error("the instructions are not cached")
	}
	var marked []string
	for _, m := range body.Messages {
		for _, b := range m.Content {
			if b["cache_control"] != nil {
				marked = append(marked, b["tool_use_id"].(string))
			}
		}
	}
	// Only the newest block: the API allows four marks, and runs have many steps.
	if strings.Join(marked, ",") != "c" {
		t.Errorf("cached blocks = %v, want only the newest result", marked)
	}

	u := resp.Usage
	if u.InputTokens != 21010 || u.CacheReadTokens != 20000 || u.CacheWriteTokens != 1000 {
		t.Errorf("usage = %+v", u)
	}
	// 10 at $4, 20000 at $0.20, 1000 at $5 and 100 at $20 per million.
	if want := 0.01104; math.Abs(u.CostUSD-want) > 1e-9 {
		t.Errorf("cost = %v, want %v", u.CostUSD, want)
	}
}

func TestAnthropicDoesNotCacheASingleQuestion(t *testing.T) {
	body, _ := complete(t, Request{Model: "claude-opus-5-5", Turns: []Turn{{Role: TurnUser, Text: "Hi"}}})
	if body.Messages[0].Content[0]["cache_control"] != nil {
		t.Error("a question without a next step pays for a cache nobody reads")
	}
}

func TestPriceWithoutCachePrices(t *testing.T) {
	p := Price{InputPerMTok: 10, OutputPerMTok: 50}
	u := events.Usage{InputTokens: 3_000_000, CacheReadTokens: 1_000_000, CacheWriteTokens: 1_000_000, OutputTokens: 1_000_000}
	if got, want := p.Cost(u), 10+1+12.5+50; math.Abs(got-want) > 1e-9 {
		t.Errorf("cost = %v, want %v", got, want)
	}
}
