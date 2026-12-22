package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// sseServer answers with body, flushed a few bytes at a time so that lines,
// JSON and runes are split across reads. cut drops the connection at the end.
func sseServer(t *testing.T, contentType, body string, cut bool, sent *map[string]any) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if sent != nil {
			_ = json.Unmarshal(raw, sent)
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Retry-After", "7")
		for i := 0; i < len(body); i += 7 {
			_, _ = io.WriteString(w, body[i:min(i+7, len(body))])
			w.(http.Flusher).Flush()
		}
		if cut {
			panic(http.ErrAbortHandler)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func complete(t *testing.T, p Provider, model string, stream bool) (*Response, []string, error) {
	t.Helper()
	var deltas []string
	req := Request{Model: model, Turns: []Turn{{Role: TurnUser, Text: "hi"}}}
	if stream {
		req.OnDelta = func(s string) { deltas = append(deltas, s) }
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := p.Complete(ctx, req)
	return resp, deltas, err
}

// same checks that a streamed reply is the one a plain request gives.
func same(t *testing.T, plain, streamed *Response) {
	t.Helper()
	p, s := *plain, *streamed
	p.ToolCalls, s.ToolCalls = slices.Clone(p.ToolCalls), slices.Clone(s.ToolCalls)
	p.Usage.LatencyMS, s.Usage.LatencyMS = 0, 0
	var pn, sn any
	_ = json.Unmarshal(p.Native, &pn)
	_ = json.Unmarshal(s.Native, &sn)
	if !reflect.DeepEqual(pn, sn) {
		t.Errorf("native\nplain    %s\nstreamed %s", p.Native, s.Native)
	}
	var pa, sa []any
	for i := range p.ToolCalls {
		var v any
		_ = json.Unmarshal(p.ToolCalls[i].Input, &v)
		pa = append(pa, v)
	}
	for i := range s.ToolCalls {
		var v any
		_ = json.Unmarshal(s.ToolCalls[i].Input, &v)
		sa = append(sa, v)
	}
	if !reflect.DeepEqual(pa, sa) {
		t.Errorf("tool inputs %v, %v", pa, sa)
	}
	for i := range min(len(p.ToolCalls), len(s.ToolCalls)) {
		p.ToolCalls[i].Input, s.ToolCalls[i].Input = nil, nil
	}
	p.Native, s.Native = nil, nil
	if !reflect.DeepEqual(p, s) {
		t.Errorf("response\nplain    %+v\nstreamed %+v", p, s)
	}
}

func sse(pairs ...string) string {
	var b strings.Builder
	for i := 0; i < len(pairs); i += 2 {
		b.WriteString("event: " + pairs[i] + "\ndata: " + pairs[i+1] + "\n\n")
	}
	return b.String()
}

var anthropicStart = []string{
	"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"cache_creation_input_tokens":20,"cache_read_input_tokens":70,"output_tokens":1}}}`,
	"ping", `{"type":"ping"}`,
	"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Olá, "}}`,
	"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"mundo ✓"}}`,
}

func TestAnthropicStream(t *testing.T) {
	body := sse(append(anthropicStart,
		"content_block_stop", `{"type":"content_block_stop","index":0}`,
		"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t1","name":"look","input":{}}}`,
		"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":""}}`,
		"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"id\": \"A-"}}`,
		"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1\"}"}}`,
		"content_block_stop", `{"type":"content_block_stop","index":1}`,
		"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"t2","name":"list","input":{}}}`,
		"content_block_stop", `{"type":"content_block_stop","index":2}`,
		"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":50}}`,
		"message_stop", `{"type":"message_stop"}`)...)
	plainBody := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[
		{"type":"text","text":"Olá, mundo ✓"},
		{"type":"tool_use","id":"t1","name":"look","input":{"id":"A-1"}},
		{"type":"tool_use","id":"t2","name":"list","input":{}}],
		"stop_reason":"tool_use","stop_sequence":null,
		"usage":{"input_tokens":10,"cache_creation_input_tokens":20,"cache_read_input_tokens":70,"output_tokens":50}}`

	var sent map[string]any
	streamed, deltas, err := complete(t, NewAnthropic("k", sseServer(t, "text/event-stream; charset=utf-8", body, false, &sent)), "claude-opus-5-5", true)
	if err != nil {
		t.Fatal(err)
	}
	if sent["stream"] != true || !reflect.DeepEqual(deltas, []string{"Olá, ", "mundo ✓"}) {
		t.Fatalf("stream %v, deltas %q", sent["stream"], deltas)
	}
	sent = nil
	plain, _, err := complete(t, NewAnthropic("k", sseServer(t, "application/json", plainBody, false, &sent)), "claude-opus-5-5", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sent["stream"]; ok {
		t.Fatal("a call nobody listens to must not ask for a stream")
	}
	same(t, plain, streamed)

	// A gateway that ignores "stream" and answers with JSON.
	whole, _, err := complete(t, NewAnthropic("k", sseServer(t, "application/json", plainBody, false, nil)), "claude-opus-5-5", true)
	if err != nil {
		t.Fatal(err)
	}
	same(t, plain, whole)
}

func TestAnthropicStreamFailures(t *testing.T) {
	failed := func(kind string) string {
		return sse(append(anthropicStart, "error", `{"type":"error","error":{"type":"`+kind+`","message":"nope"}}`)...)
	}
	for _, c := range []struct {
		name, body, code string
		cut, retryable   bool
	}{
		{"overloaded", failed("overloaded_error"), "overloaded", false, true},
		{"rate limited", failed("rate_limit_error"), "rate_limited", false, true},
		{"server error", failed("api_error"), "server_error", false, true},
		{"bad request", failed("invalid_request_error"), "invalid_request", false, false},
		{"refusal", sse(append(anthropicStart, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null},"usage":{"output_tokens":5}}`,
			"message_stop", `{"type":"message_stop"}`)...), "refusal", false, false},
		{"ended early", sse(anthropicStart...), "network_error", false, true},
		{"connection lost", sse(anthropicStart...), "network_error", true, true},
		{"connection lost mid event", sse(anthropicStart...) + "event: content_block_delta\ndata: {\"ty", "network_error", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, deltas, err := complete(t, NewAnthropic("k", sseServer(t, "text/event-stream", c.body, c.cut, nil)), "claude-opus-5-5", true)
			var le *Error
			if !errors.As(err, &le) || resp != nil || le.Code != c.code || le.Retryable != c.retryable {
				t.Fatalf("resp %v err %#v", resp, err)
			}
			if len(deltas) != 2 {
				t.Fatalf("deltas %q", deltas)
			}
			if (le.Code == "overloaded" || le.Code == "rate_limited") && le.RetryAfter != 7*time.Second {
				t.Fatalf("Retry-After %s", le.RetryAfter)
			}
		})
	}
}

func chunks(data ...string) string {
	var b strings.Builder
	for _, d := range data {
		b.WriteString("data: " + d + "\n\n")
	}
	return b.String()
}

var openaiStart = []string{
	`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}],"usage":null}`,
	`{"id":"c1","choices":[{"index":0,"delta":{"content":"Olá, "},"finish_reason":null}],"usage":null}`,
	`{"id":"c1","choices":[{"index":0,"delta":{"content":"mundo ✓"},"finish_reason":null}],"usage":null}`,
}

func TestOpenAIStream(t *testing.T) {
	body := ": comment\n\n" + chunks(append(openaiStart,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"look","arguments":""},"extra_content":{"sig":"x"}}]},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"id\":"}}]},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"b","type":"function","function":{"name":"list","arguments":"{}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"A-1\"}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":null}`,
		`{"id":"c1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":70}}}`,
		`[DONE]`)...)
	plainBody := `{"id":"c1","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"Olá, mundo ✓","tool_calls":[
		{"id":"a","type":"function","function":{"name":"look","arguments":"{\"id\":\"A-1\"}"},"extra_content":{"sig":"x"}},
		{"id":"b","type":"function","function":{"name":"list","arguments":"{}"}}]}}],
		"usage":{"prompt_tokens":100,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":70}}}`

	var sent map[string]any
	streamed, deltas, err := complete(t, NewOpenAI("k", sseServer(t, "text/event-stream", body, false, &sent)), "gpt-x", true)
	if err != nil {
		t.Fatal(err)
	}
	if sent["stream"] != true || sent["stream_options"].(map[string]any)["include_usage"] != true ||
		!reflect.DeepEqual(deltas, []string{"Olá, ", "mundo ✓"}) {
		t.Fatalf("sent %v, deltas %q", sent, deltas)
	}
	plain, _, err := complete(t, NewOpenAI("k", sseServer(t, "application/json", plainBody, false, nil)), "gpt-x", false)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Usage.CacheReadTokens != 70 {
		t.Fatalf("usage %+v", plain.Usage)
	}
	same(t, plain, streamed)
	whole, _, err := complete(t, NewOpenAI("k", sseServer(t, "application/json", plainBody, false, nil)), "gpt-x", true)
	if err != nil {
		t.Fatal(err)
	}
	same(t, plain, whole)
}

func TestOpenAIStreamFailures(t *testing.T) {
	then := func(more ...string) string { return chunks(append(openaiStart, more...)...) }
	for _, c := range []struct {
		name, body, code string
		cut, retryable   bool
	}{
		{"rate limited", then(`{"error":{"message":"slow down","type":"requests","code":"rate_limit_exceeded"}}`), "rate_limited", false, true},
		{"no credit", then(`{"error":{"message":"pay","type":"insufficient_quota","code":"insufficient_quota"}}`), "insufficient_quota", false, false},
		{"server error", then(`{"error":{"message":"oops","type":"server_error"}}`), "server_error", false, true},
		{"error event", then() + "event: error\ndata: {\"message\":\"oops\"}\n\n", "server_error", false, true},
		{"numeric code", then(`{"error":{"message":"busy","code":529}}`), "overloaded", false, true},
		{"refusal", then(`{"choices":[{"index":0,"delta":{"refusal":"no"},"finish_reason":"stop"}]}`, `[DONE]`), "refusal", false, false},
		{"ended early", then(), "network_error", false, true},
		{"connection lost", then(), "network_error", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, deltas, err := complete(t, NewOpenAI("k", sseServer(t, "text/event-stream", c.body, c.cut, nil)), "gpt-x", true)
			var le *Error
			if !errors.As(err, &le) || resp != nil || le.Code != c.code || le.Retryable != c.retryable {
				t.Fatalf("resp %v err %#v", resp, err)
			}
			if len(deltas) != 2 {
				t.Fatalf("deltas %q", deltas)
			}
			if le.Code == "rate_limited" && le.RetryAfter != 7*time.Second {
				t.Fatalf("Retry-After %s", le.RetryAfter)
			}
		})
	}
}

func TestScriptStreams(t *testing.T) {
	s := &Script{Replies: []ScriptReply{{Text: "one two  three", ChunkDelayMS: 1}}}
	resp, deltas, err := complete(t, s, "x", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(deltas) < 3 || strings.Join(deltas, "") != resp.Text {
		t.Fatalf("deltas %q, text %q", deltas, resp.Text)
	}
}
