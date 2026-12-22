package integration

import (
	"strings"
	"testing"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

// An agent registered with a header naming a variable the operator did not
// bind gets an error, and the tool's server never receives the request.
func TestUnboundToolVariableNeverReachesTheServer(t *testing.T) {
	drainQueue(t)
	t.Setenv("SINUELO_TEST_TOOL_SECRET", "s3cr3t-value")
	e := newEnv(t)
	tool := newScripted(t, jsonReply(200, `{"ok":true}`))
	model := newScripted(t, anthropicToolUse("toolu_e", "get_customer", `{"id":"1"}`), anthropicText("could not"))
	startLLMWorker(t, model.URL, "")
	cfg := customerTool(tool.URL, false)
	cfg["executor"].(map[string]any)["headers"] = map[string]string{"Authorization": "env:SINUELO_TEST_TOOL_SECRET"}
	runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "tools": []any{cfg}}))
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if tool.calls() != 0 {
		t.Fatalf("the tool server received %d requests", tool.calls())
	}
	if s := e.steps(runID)["tool:1:toolu_e"]; s.Status != domain.StepFailed || s.Attempt != 1 {
		t.Fatalf("tool step = %+v", s)
	}
	second := model.body(1)
	if !strings.Contains(second, "SINUELO_TEST_TOOL_SECRET") || !strings.Contains(second, "SINUELO_TOOL_ENV") {
		t.Fatalf("model did not get the reason: %s", second)
	}
	for _, ev := range e.journal(runID) {
		if strings.Contains(string(ev.Payload), "s3cr3t-value") {
			t.Fatalf("the value is in the journal: %s", ev.Payload)
		}
	}
}

// A redirect after a non-idempotent POST may mean it was handled, so a person
// decides instead of the runtime calling again.
func TestRedirectedNonIdempotentToolSuspends(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	other := newScripted(t)
	tool := newScripted(t, jsonReply(303, ``, "Location", other.URL))
	model := newScripted(t, anthropicToolUse("toolu_s", "get_customer", `{"id":"1"}`))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{customerTool(tool.URL, false)},
	}))
	r := e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
	if r.SuspendReason == nil || *r.SuspendReason != "reconciliation_required" {
		t.Fatalf("reason = %v", r.SuspendReason)
	}
	if tool.calls() != 1 || other.calls() != 0 {
		t.Fatalf("tool=%d other=%d", tool.calls(), other.calls())
	}
}
