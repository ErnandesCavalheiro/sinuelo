package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/agent"
	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/engine"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/llm"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
	"github.com/ErnandesCavalheiro/sinuelo/internal/worker"
)

// scripted is a fake HTTP endpoint that answers call i with script[i] and
// records every request.
type scripted struct {
	mu      sync.Mutex
	script  []func(w http.ResponseWriter)
	bodies  []string
	headers []http.Header
	*httptest.Server
}

func newScripted(t *testing.T, script ...func(w http.ResponseWriter)) *scripted {
	s := &scripted{script: script}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		i := len(s.bodies)
		s.bodies = append(s.bodies, string(b))
		s.headers = append(s.headers, r.Header.Clone())
		s.mu.Unlock()
		if i >= len(s.script) {
			http.Error(w, "unexpected call", 500)
			return
		}
		s.script[i](w)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *scripted) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func (s *scripted) body(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[i]
}

func jsonReply(status int, body string, headers ...string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func anthropicToolUse(id, name, input string) func(w http.ResponseWriter) {
	return jsonReply(200, fmt.Sprintf(`{"id":"msg_%s","type":"message","role":"assistant","model":"claude-opus-5-5",
		"content":[{"type":"text","text":"Let me check."},{"type":"tool_use","id":"%s","name":"%s","input":%s}],
		"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":100,"output_tokens":20}}`, id, id, name, input))
}

func anthropicText(text string) func(w http.ResponseWriter) {
	return jsonReply(200, fmt.Sprintf(`{"id":"msg_final","type":"message","role":"assistant","model":"claude-opus-5-5",
		"content":[{"type":"text","text":%q}],
		"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":150,"output_tokens":30}}`, text))
}

func anthropicError(status int, typ string, headers ...string) func(w http.ResponseWriter) {
	return jsonReply(status, fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"scripted"}}`, typ), headers...)
}

func startLLMWorker(t *testing.T, anthropicURL, openaiURL string) {
	t.Helper()
	startLLMWorkerWith(t, fastConfig("llm-"+uuid.NewString()[:6], 4), anthropicURL, openaiURL)
}

func startLLMWorkerWith(t *testing.T, cfg worker.Config, anthropicURL, openaiURL string) {
	t.Helper()
	reg := agent.NewRegistry(llm.NewAnthropic("test-key", anthropicURL), llm.NewOpenAI("test-key", openaiURL))
	eng := &engine.Engine{Store: st, Agents: reg, Logger: quiet}
	w := worker.New(cfg, st, eng, quiet)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func (e *env) llmAgent(cfg map[string]any) uuid.UUID {
	e.t.Helper()
	var a store.Agent
	if code := e.do("POST", "/v1/agents", map[string]any{"name": "llm", "configuration": cfg}, nil, &a); code != 201 && code != 200 {
		e.t.Fatalf("create agent: %d", code)
	}
	return a.ID
}

func customerTool(url string, idempotent bool) map[string]any {
	return map[string]any{
		"name": "get_customer", "description": "Fetch a customer",
		"input_schema": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}, "required": []string{"id"}},
		"executor":     map[string]any{"type": "http", "url": url, "timeout_ms": 2000},
		"idempotent":   idempotent,
		"retry":        map[string]any{"max_attempts": 3, "initial_interval_ms": 10},
	}
}

func (e *env) startRun(agentID uuid.UUID) uuid.UUID {
	e.t.Helper()
	var r store.Run
	if code := e.do("POST", "/v1/runs", map[string]any{"agent_id": agentID, "input": map[string]any{"message": "Analyze customer 123"}}, nil, &r); code != 201 {
		e.t.Fatalf("create run: %d", code)
	}
	return r.ID
}

func (e *env) waitStatus(id uuid.UUID, want domain.RunStatus, timeout time.Duration) store.Run {
	e.t.Helper()
	waitFor(e.t, timeout, "run "+string(want), func() bool {
		s := e.run(id).Status
		if s.Terminal() && s != want {
			e.t.Fatalf("run ended %s, want %s: %s", s, want, e.run(id).Error)
		}
		return s == want
	})
	return e.run(id)
}

func (e *env) steps(id uuid.UUID) map[string]store.Step {
	e.t.Helper()
	list, err := st.ListSteps(context.Background(), e.tenant, id)
	if err != nil {
		e.t.Fatal(err)
	}
	m := map[string]store.Step{}
	for _, s := range list {
		m[s.Key] = s
	}
	return m
}

func TestAnthropicAgentCallsToolAndAnswers(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newScripted(t, jsonReply(200, `{"id":"123","name":"Ana","plan":"pro"}`))
	model := newScripted(t, anthropicToolUse("toolu_1", "get_customer", `{"id":"123"}`), anthropicText("Ana is on the pro plan."))
	startLLMWorker(t, model.URL, "")

	agentID := e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "instructions": "You analyze customers.", "effort": "medium",
		"tools": []any{customerTool(tool.URL, true)},
	})
	runID := e.startRun(agentID)
	r := e.waitStatus(runID, domain.RunCompleted, 10*time.Second)

	var out struct{ Text string }
	_ = json.Unmarshal(r.Output, &out)
	if out.Text != "Ana is on the pro plan." {
		t.Fatalf("output = %s", r.Output)
	}
	steps := e.steps(runID)
	if len(steps) != 3 || steps["llm:1"].Status != domain.StepCompleted ||
		steps["tool:1:toolu_1"].Status != domain.StepCompleted || steps["llm:2"].Status != domain.StepCompleted {
		t.Fatalf("steps = %+v", steps)
	}
	want := llm.Prices["claude-opus-5-5"].Cost(events.Usage{InputTokens: 100, OutputTokens: 20}) +
		llm.Prices["claude-opus-5-5"].Cost(events.Usage{InputTokens: 150, OutputTokens: 30})
	if d := r.CostUSD - want; d > 1e-6 || d < -1e-6 {
		t.Fatalf("cost = %v, want %v", r.CostUSD, want)
	}

	// The tool got a stable idempotency key and the model input.
	if got := tool.headers[0].Get("Idempotency-Key"); got != runID.String()+":tool:1:toolu_1" {
		t.Fatalf("idempotency key = %q", got)
	}
	if !strings.Contains(tool.body(0), `"input":{"id":"123"}`) {
		t.Fatalf("tool body = %s", tool.body(0))
	}

	// First request: system prompt, effort, tool schema, user message.
	first := model.body(0)
	for _, s := range []string{`"You analyze customers."`, `"effort":"medium"`, `"name":"get_customer"`, `"Analyze customer 123"`, `"model":"claude-opus-5-5"`} {
		if !strings.Contains(first, s) {
			t.Fatalf("first request missing %s: %s", s, first)
		}
	}
	// Second request replays the assistant turn verbatim and the tool result.
	second := model.body(1)
	for _, s := range []string{`"type":"tool_use"`, `"id":"toolu_1"`, `"type":"tool_result"`, `"tool_use_id":"toolu_1"`, `Ana`} {
		if !strings.Contains(second, s) {
			t.Fatalf("second request missing %s: %s", s, second)
		}
	}
	// It also starts with the first request's messages, so the provider's
	// cache of them is reused.
	messages := func(body string) []any {
		var req struct{ Messages []map[string]any }
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatal(err)
		}
		var out []any
		for _, m := range req.Messages {
			for _, b := range m["content"].([]any) {
				delete(b.(map[string]any), "cache_control")
			}
			out = append(out, m)
		}
		return out
	}
	if a, b := messages(first), messages(second); len(b) != 3 || !reflect.DeepEqual(a, b[:len(a)]) {
		t.Fatalf("history changed between requests:\n%s\n%s", first, second)
	}
}

// A cost limit that could never be reached is refused, when the run is created
// and when it is resumed with one.
func TestMaxCostNeedsAKnownPrice(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newScripted(t, jsonReply(200, `{}`))
	model := newScripted(t, anthropicToolUse("toolu_1", "get_customer", `{}`), anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	agentID := e.llmAgent(map[string]any{"model": "anthropic:claude-next", "tools": []any{customerTool(tool.URL, true)}})
	create := func(agent uuid.UUID, limits map[string]any) (int, map[string]any) {
		var out map[string]any
		code := e.do("POST", "/v1/runs", map[string]any{"agent_id": agent, "input": map[string]any{"message": "hi"}, "limits": limits}, nil, &out)
		return code, out
	}
	code, out := create(agentID, map[string]any{"max_cost": 1})
	if code != 422 || !strings.Contains(fmt.Sprint(out), "unpriced_model") || !strings.Contains(fmt.Sprint(out), "pricing") {
		t.Fatalf("create with max_cost: %d %v", code, out)
	}

	code, out = create(agentID, map[string]any{"max_steps": 1})
	if code != 201 {
		t.Fatalf("create without max_cost: %d %v", code, out)
	}
	runID := uuid.MustParse(out["id"].(string))
	e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
	resume := "/v1/runs/" + runID.String() + "/resume"
	if code := e.do("POST", resume, map[string]any{"limits": map[string]any{"max_steps": 9, "max_cost": 1}}, nil, nil); code != 422 {
		t.Fatalf("resume with max_cost: %d", code)
	}
	if code := e.do("POST", resume, map[string]any{"limits": map[string]any{"max_steps": 9}}, nil, nil); code != 200 {
		t.Fatalf("resume without max_cost: %d", code)
	}
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)

	priced := e.llmAgent(map[string]any{"model": "anthropic:claude-next",
		"pricing": map[string]any{"input_per_mtok": 1, "output_per_mtok": 2}})
	code, out = create(priced, map[string]any{"max_cost": 1})
	if code != 201 {
		t.Fatalf("create with pricing: %d %v", code, out)
	}
	if code := e.do("POST", "/v1/runs/"+out["id"].(string)+"/cancel", map[string]any{}, nil, nil); code >= 500 {
		t.Fatalf("cancel: %d", code)
	}
}

func TestLLMRateLimitIsRetried(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicError(429, "rate_limit_error", "Retry-After", "0"), anthropicText("ok"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "retry": map[string]any{"initial_interval_ms": 10},
	}))
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if s := e.steps(runID)["llm:1"]; s.Attempt != 2 {
		t.Fatalf("attempt = %d", s.Attempt)
	}
	if n := count(e.journal(runID), events.StepRetryScheduled); n != 1 {
		t.Fatalf("retries journaled = %d", n)
	}
}

func TestLLMBadRequestFailsRun(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicError(400, "invalid_request_error"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5"}))
	r := e.waitStatus(runID, domain.RunFailed, 10*time.Second)
	if !strings.Contains(string(r.Error), "invalid_request") || model.calls() != 1 {
		t.Fatalf("error=%s calls=%d", r.Error, model.calls())
	}
}

// A long Retry-After parks the run in WAITING (no worker held) and the reaper
// brings it back when due.
func TestLongRetryParksRunAndResumes(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicError(529, "overloaded_error", "Retry-After", "3"), anthropicText("ok"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5"}))
	e.waitStatus(runID, domain.RunWaiting, 5*time.Second)
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	evs := e.journal(runID)
	if count(evs, events.RunWaiting) != 1 || count(evs, events.RunResumed) != 1 || count(evs, events.RunStarted) != 2 {
		t.Fatalf("waiting=%d resumed=%d started=%d", count(evs, events.RunWaiting), count(evs, events.RunResumed), count(evs, events.RunStarted))
	}
}

func TestIdempotentToolRetriedWithSameKey(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newScripted(t, jsonReply(503, `busy`), jsonReply(502, `bad gateway`), jsonReply(200, `{"name":"Ana"}`))
	model := newScripted(t, anthropicToolUse("toolu_9", "get_customer", `{"id":"1"}`), anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{customerTool(tool.URL, true)},
	}))
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if s := e.steps(runID)["tool:1:toolu_9"]; s.Attempt != 3 || s.Status != domain.StepCompleted {
		t.Fatalf("tool step = %+v", s)
	}
	keys := map[string]bool{}
	for _, h := range tool.headers {
		keys[h.Get("Idempotency-Key")] = true
	}
	if len(keys) != 1 || tool.calls() != 3 {
		t.Fatalf("calls=%d keys=%v", tool.calls(), keys)
	}
}

// A non-idempotent tool whose outcome is unknown is never retried blindly.
func TestNonIdempotentAmbiguousToolSuspends(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newScripted(t, jsonReply(500, `boom`))
	model := newScripted(t, anthropicToolUse("toolu_p", "get_customer", `{"id":"1"}`))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{customerTool(tool.URL, false)},
	}))
	r := e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
	if r.SuspendReason == nil || *r.SuspendReason != "reconciliation_required" {
		t.Fatalf("reason = %v", r.SuspendReason)
	}
	if s := e.steps(runID)["tool:1:toolu_p"]; s.Status != domain.StepUnknown || tool.calls() != 1 {
		t.Fatalf("step=%s calls=%d", s.Status, tool.calls())
	}
}

// A non-idempotent tool that said "not processed" (503) is safe to retry.
func TestNonIdempotentToolRetriedWhenNotProcessed(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newScripted(t, jsonReply(503, `busy`, "Retry-After", "0"), jsonReply(200, `{"ok":true}`))
	model := newScripted(t, anthropicToolUse("toolu_q", "get_customer", `{"id":"1"}`), anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{customerTool(tool.URL, false)},
	}))
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if tool.calls() != 2 {
		t.Fatalf("calls = %d", tool.calls())
	}
}

// A tool rejecting the call is reported back to the model, which carries on.
func TestToolRejectionGoesBackToModel(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newScripted(t, jsonReply(404, `{"error":"customer not found"}`))
	model := newScripted(t, anthropicToolUse("toolu_r", "get_customer", `{"id":"999"}`), anthropicText("That customer does not exist."))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{customerTool(tool.URL, true)},
	}))
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if s := e.steps(runID)["tool:1:toolu_r"]; s.Status != domain.StepFailed || s.Attempt != 1 {
		t.Fatalf("tool step = %+v", s)
	}
	second := model.body(1)
	if !strings.Contains(second, `"is_error":true`) || !strings.Contains(second, "customer not found") {
		t.Fatalf("model did not get the tool error: %s", second)
	}
}

func TestOpenAIAgent(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newScripted(t, jsonReply(200, `{"name":"Bia"}`))
	model := newScripted(t,
		jsonReply(200, `{"id":"chatcmpl-1","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
			"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_customer","arguments":"{\"id\":\"7\"}"}}]}}],
			"usage":{"prompt_tokens":50,"completion_tokens":10}}`),
		jsonReply(200, `{"id":"chatcmpl-2","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Bia."}}],
			"usage":{"prompt_tokens":80,"completion_tokens":5}}`))
	startLLMWorker(t, "", model.URL)
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "openai:gpt-4.1", "instructions": "be brief", "tools": []any{customerTool(tool.URL, true)},
	}))
	r := e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if !strings.Contains(string(r.Output), "Bia.") {
		t.Fatalf("output = %s", r.Output)
	}
	second := model.body(1)
	for _, s := range []string{`"role":"tool"`, `"tool_call_id":"call_1"`, `"tool_calls"`, `Bia`} {
		if !strings.Contains(second, s) {
			t.Fatalf("second request missing %s: %s", s, second)
		}
	}
}

func TestInvalidLLMConfigRejected(t *testing.T) {
	e := newEnv(t)
	bad := []map[string]any{
		{"model": "claude-opus-5-5"},
		{"model": "anthropic:claude-opus-5-5", "effort": "turbo"},
		{"model": "anthropic:claude-opus-5-5", "tools": []any{map[string]any{"name": "x", "input_schema": map[string]any{"type": "string"}}}},
	}
	for _, cfg := range bad {
		if code := e.do("POST", "/v1/agents", map[string]any{"name": "bad", "configuration": cfg}, nil, nil); code != 400 {
			t.Fatalf("accepted %v: %d", cfg, code)
		}
	}
}
