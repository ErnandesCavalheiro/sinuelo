package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ScriptReply is one scripted model answer. Text may use {{message}} (the
// latest user message) and {{result}} (the tool results the model just got).
// DelayMS passes before the reply starts and ChunkDelayMS between its words,
// which is how a streaming model is imitated.
type ScriptReply struct {
	Text      string       `json:"text,omitempty"`
	ToolCalls []ScriptCall `json:"tool_calls,omitempty"`
	DelayMS   int          `json:"delay_ms,omitempty"`
	// ChunkDelayMS is the time between the words of Text.
	ChunkDelayMS int `json:"chunk_delay_ms,omitempty"`
}

type ScriptCall struct {
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// Script is a deterministic stand-in for a model: the Nth model call of a
// run gets the Nth reply. It lets examples and demos exercise tools,
// approvals and crashes without an API key or any cost. Replies are a
// function of the journaled conversation, so replay is exact.
type Script struct{ Replies []ScriptReply }

func (s *Script) Name() string { return "script" }

func (s *Script) Complete(ctx context.Context, req Request) (*Response, error) {
	n, message, results := 0, "", []string{}
	for _, t := range req.Turns {
		switch t.Role {
		case TurnUser:
			message = t.Text // the latest user message
		case TurnAssistant:
			n++
			results = results[:0]
		case TurnToolResults:
			results = results[:0]
			for _, r := range t.Results {
				results = append(results, r.Content)
			}
		}
	}
	if len(s.Replies) == 0 {
		return nil, fmt.Errorf("script model has no replies")
	}
	r := s.Replies[min(n, len(s.Replies)-1)]
	if n >= len(s.Replies) {
		r = ScriptReply{Text: r.Text} // past the end: just answer
	}
	if err := sleep(ctx, r.DelayMS); err != nil {
		return nil, err
	}
	text := strings.NewReplacer("{{message}}", message, "{{result}}", strings.Join(results, "\n")).Replace(r.Text)
	if req.OnDelta != nil || r.ChunkDelayMS > 0 {
		for i, word := range strings.SplitAfter(text, " ") {
			if i > 0 {
				if err := sleep(ctx, r.ChunkDelayMS); err != nil {
					return nil, err
				}
			}
			if req.OnDelta != nil && word != "" {
				req.OnDelta(word)
			}
		}
	}

	content := []map[string]any{}
	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	resp := &Response{Text: text, StopReason: "end_turn"}
	for i, c := range r.ToolCalls {
		in := c.Input
		if len(in) == 0 {
			in = json.RawMessage(`{}`)
		}
		id := fmt.Sprintf("call_%d_%d", n+1, i+1)
		resp.ToolCalls = append(resp.ToolCalls, ToolCall{ID: id, Name: c.Name, Input: in})
		content = append(content, map[string]any{"type": "tool_use", "id": id, "name": c.Name, "input": in})
		resp.StopReason = "tool_use"
	}
	resp.Native, _ = json.Marshal(map[string]any{"role": "assistant", "content": content})
	words := func(s string) int { return len(strings.Fields(s)) + 1 }
	resp.Usage.Model = "script:" + req.Model
	resp.Usage.InputTokens = words(message) * (n + 1)
	resp.Usage.OutputTokens = words(text) + 10*len(r.ToolCalls)
	return resp, nil
}

func sleep(ctx context.Context, ms int) error {
	if ms <= 0 {
		return nil
	}
	select {
	case <-time.After(time.Duration(ms) * time.Millisecond):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
