package llm

import (
	"context"
	"encoding/json"
	"testing"
)

func TestScriptRepliesInOrder(t *testing.T) {
	s := &Script{Replies: []ScriptReply{
		{Text: "Looking up.", ToolCalls: []ScriptCall{{Name: "get_customer", Input: json.RawMessage(`{"id":"42"}`)}}},
		{Text: "Found: {{result}}"},
	}}
	r1, err := s.Complete(context.Background(), Request{Turns: []Turn{{Role: TurnUser, Text: "who is 42?"}}})
	if err != nil || len(r1.ToolCalls) != 1 || r1.ToolCalls[0].Name != "get_customer" {
		t.Fatalf("%+v %v", r1, err)
	}
	r2, _ := s.Complete(context.Background(), Request{Turns: []Turn{
		{Role: TurnUser, Text: "who is 42?"},
		{Role: TurnAssistant, Native: r1.Native},
		{Role: TurnToolResults, Results: []ToolResult{{CallID: r1.ToolCalls[0].ID, Content: "Carla"}}},
	}})
	if r2.Text != "Found: Carla" || len(r2.ToolCalls) != 0 {
		t.Fatalf("%+v", r2)
	}
}
