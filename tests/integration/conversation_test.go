package integration

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// A conversation replies, waits with no worker holding it, takes the next
// message (with an approval gate in between) and completes when ended.
func TestConversationWithApproval(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newScripted(t, jsonReply(200, `{"id":"9","name":"Ana"}`))
	model := newScripted(t,
		anthropicText("Hi! Which customer?"),
		anthropicToolUse("toolu_c", "get_customer", `{"id":"9"}`),
		anthropicText("Customer 9 is Ana."),
	)
	startLLMWorker(t, model.URL, "")
	gated := customerTool(tool.URL, true)
	gated["requires_approval"] = true
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "conversation": true, "tools": []any{gated},
	}))
	path := "/v1/runs/" + runID.String()

	// First reply, then waiting for a message.
	r := e.waitStatus(runID, domain.RunWaiting, 10*time.Second)
	if r.SuspendReason == nil || *r.SuspendReason != events.WaitingForMessage {
		t.Fatalf("reason = %v", r.SuspendReason)
	}
	if !strings.Contains(string(r.Output), "Which customer?") {
		t.Fatalf("output = %s", r.Output)
	}

	// Sending while not waiting is a conflict; empty is a bad request.
	if code := e.do("POST", path+"/messages", map[string]any{"message": " "}, nil, nil); code != 400 {
		t.Fatalf("empty message: %d", code)
	}
	if code := e.do("POST", path+"/messages", map[string]any{"message": "Look up customer 9"}, nil, nil); code != 200 {
		t.Fatalf("send: %d", code)
	}
	if code := e.do("POST", path+"/messages", map[string]any{"message": "again"}, nil, nil); code != 409 {
		t.Fatalf("send while busy: %d", code)
	}

	// The tool needs approval.
	r = e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
	var list struct{ Data []store.Approval }
	e.do("GET", "/v1/approvals?status=pending&run_id="+runID.String(), nil, nil, &list)
	if len(list.Data) != 1 {
		t.Fatalf("approvals = %+v", list.Data)
	}
	e.do("POST", path+"/approvals/"+list.Data[0].ID.String(), map[string]any{"decision": "approve"}, nil, nil)

	// Second reply, waiting again.
	waitFor(t, 10*time.Second, "second reply", func() bool {
		r = e.run(runID)
		return r.Status == domain.RunWaiting && strings.Contains(string(r.Output), "Ana")
	})
	if tool.calls() != 1 || model.calls() != 3 {
		t.Fatalf("tool=%d model=%d", tool.calls(), model.calls())
	}
	// The model saw the whole conversation, in order.
	third := model.body(2)
	order := []string{"Analyze customer 123", "Which customer?", "Look up customer 9", "tool_result"}
	at := 0
	for _, s := range order {
		i := strings.Index(third[at:], s)
		if i < 0 {
			t.Fatalf("third request missing %q after offset %d: %s", s, at, third)
		}
		at += i
	}

	// Ending completes with the last reply.
	if code := e.do("POST", path+"/end", nil, nil, nil); code != 200 {
		t.Fatalf("end: %d", code)
	}
	r = e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	var out struct{ Text string }
	_ = json.Unmarshal(r.Output, &out)
	if out.Text != "Customer 9 is Ana." {
		t.Fatalf("final output = %s", r.Output)
	}
	if code := e.do("POST", path+"/messages", map[string]any{"message": "hi"}, nil, nil); code != 409 {
		t.Fatalf("send after end: %d", code)
	}
	evs := e.journal(runID)
	if count(evs, events.AgentReplied) != 2 || count(evs, events.MessageReceived) != 1 {
		t.Fatalf("replied=%d received=%d", count(evs, events.AgentReplied), count(evs, events.MessageReceived))
	}
}

// Without "conversation": true the run completes after the first reply.
func TestNonConversationRejectsMessages(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5"}))
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if code := e.do("POST", "/v1/runs/"+runID.String()+"/messages", map[string]any{"message": "hi"}, nil, nil); code != 409 {
		t.Fatalf("send: %d", code)
	}
}
