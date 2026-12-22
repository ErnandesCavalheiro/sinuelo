package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// anthropicStub records request bodies and answers with a fixed reply.
func anthropicStub(t *testing.T) (*Anthropic, *[]map[string]any) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body: %v", err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
			"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
			"usage":{"input_tokens":1000,"cache_creation_input_tokens":2000,"cache_read_input_tokens":7000,"output_tokens":500}}`)
	}))
	t.Cleanup(srv.Close)
	return NewAnthropic("test", srv.URL), &bodies
}

// marked lists the "message.block" positions that carry cache_control, and
// removes the markers.
func marked(body map[string]any) (at [][2]int) {
	for i, m := range body["messages"].([]any) {
		for j, b := range m.(map[string]any)["content"].([]any) {
			block := b.(map[string]any)
			if _, ok := block["cache_control"]; ok {
				at = append(at, [2]int{i, j})
				delete(block, "cache_control")
			}
		}
	}
	return at
}

func TestAnthropicCachesTheHistory(t *testing.T) {
	a, bodies := anthropicStub(t)
	native := json.RawMessage(`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"look","input":{"b":1,"a":2}},{"type":"tool_use","id":"t2","name":"look","input":{}}]}`)
	results := make([]ToolResult, 40) // more blocks than the lookback window
	for i := range results {
		results[i] = ToolResult{CallID: "t1", Content: "r"}
	}
	turns := []Turn{{Role: TurnUser, Text: "hi"}}
	call := func() *Response {
		t.Helper()
		resp, err := a.Complete(context.Background(), Request{Model: "claude-opus-5-5", System: "sys",
			Tools: []ToolDef{{Name: "look", InputSchema: json.RawMessage(`{"type":"object"}`)}}, Turns: turns})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	resp := call()
	if u := resp.Usage; u.InputTokens != 10_000 || u.CacheWriteTokens != 2000 || u.CacheReadTokens != 7000 || u.CostUSD != 0.0254 {
		t.Fatalf("usage %+v", u)
	}
	turns = append(turns, Turn{Role: TurnAssistant, Native: native}, Turn{Role: TurnToolResults, Results: results[:2]})
	call()
	turns = append(turns, Turn{Role: TurnAssistant, Native: native}, Turn{Role: TurnToolResults, Results: results})
	call()

	want := [][][2]int{
		{{0, 0}},
		{{0, 0}, {2, 1}},
		// The previous request's breakpoint is marked again, so it is found
		// however many blocks came after it.
		{{2, 1}, {4, 39}},
	}
	var previous []any
	for i, body := range *bodies {
		if got := marked(body); !reflect.DeepEqual(got, want[i]) {
			t.Errorf("request %d: breakpoints %v, want %v", i, got, want[i])
		}
		system := body["system"].([]any)[0].(map[string]any)
		if _, ok := system["cache_control"]; !ok {
			t.Errorf("request %d: system prompt not marked", i)
		}
		messages := body["messages"].([]any)
		if i > 0 && !reflect.DeepEqual(messages[:len(previous)], previous) {
			t.Errorf("request %d does not start with the previous one", i)
		}
		previous = messages
	}
	var sent, journaled any
	_ = json.Unmarshal(native, &journaled)
	sent = previous[1]
	if !reflect.DeepEqual(sent, journaled) {
		t.Errorf("assistant turn changed: %v", sent)
	}
}

// A run that makes one model call has nothing to reuse the history, so it does
// not pay to write it.
func TestAnthropicSingleCallSkipsHistoryCache(t *testing.T) {
	a, bodies := anthropicStub(t)
	_, err := a.Complete(context.Background(), Request{Model: "claude-opus-5-5", SingleCall: true,
		Turns: []Turn{{Role: TurnUser, Text: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := marked((*bodies)[0]); got != nil {
		t.Fatalf("breakpoints %v", got)
	}
}
