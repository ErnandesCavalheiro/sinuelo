package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

func workerTool(name string, idempotent bool, extra map[string]any) map[string]any {
	t := map[string]any{
		"name": name, "description": "worker tool",
		"input_schema": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}},
		"executor":     map[string]any{"type": "worker", "queue": "default"},
		"idempotent":   idempotent,
		"retry":        map[string]any{"max_attempts": 3, "initial_interval_ms": 10},
	}
	for k, v := range extra {
		t[k] = v
	}
	return t
}

// poll acts as a tool worker: long-polls for one task.
func (e *env) poll(tools ...string) *store.Task {
	e.t.Helper()
	var task store.Task
	code := e.do("POST", "/v1/tasks/poll", map[string]any{"worker_id": "py-1", "serves": map[string][]string{"llm": tools}, "wait_seconds": 5}, nil, &task)
	if code == http.StatusNoContent {
		return nil
	}
	if code != 200 {
		e.t.Fatalf("poll: %d", code)
	}
	return &task
}

func TestWorkerToolTaskLifecycle(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicToolUse("toolu_w", "lookup", `{"id":"42"}`), anthropicText("Found it."))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{workerTool("lookup", true, nil)},
	}))

	task := e.poll("lookup")
	if task == nil || task.RunID != runID || task.StepKey != "tool:1:toolu_w" || string(task.Input) != `{"id":"42"}` {
		t.Fatalf("task = %+v", task)
	}
	if task.IdempotencyKey != runID.String()+":tool:1:toolu_w" || task.Attempt != 1 {
		t.Fatalf("task = %+v", task)
	}
	if r := e.run(runID); r.Status != domain.RunWaiting {
		t.Fatalf("run while tool runs = %s", r.Status)
	}
	if code := e.do("POST", "/v1/tasks/"+task.ID.String()+"/heartbeat", map[string]any{"fencing_token": task.FencingToken}, nil, nil); code != 200 {
		t.Fatalf("heartbeat: %d", code)
	}
	if code := e.do("POST", "/v1/tasks/"+task.ID.String()+"/complete", map[string]any{"fencing_token": task.FencingToken + 1, "output": 1}, nil, nil); code != 409 {
		t.Fatalf("stale token accepted: %d", code)
	}
	if code := e.do("POST", "/v1/tasks/"+task.ID.String()+"/complete", map[string]any{
		"fencing_token": task.FencingToken, "output": map[string]any{"name": "Carla"}}, nil, nil); code != 204 {
		t.Fatalf("complete: %d", code)
	}
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if !strings.Contains(model.body(1), "Carla") {
		t.Fatalf("model did not get tool output: %s", model.body(1))
	}
	if code := e.do("POST", "/v1/tasks/"+task.ID.String()+"/complete", map[string]any{"fencing_token": task.FencingToken}, nil, nil); code != 409 {
		t.Fatalf("double complete: %d", code)
	}
}

func TestWorkerToolRetryWhenNotProcessed(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicToolUse("toolu_r1", "lookup", `{}`), anthropicText("ok"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{workerTool("lookup", false, nil)},
	}))
	first := e.poll("lookup")
	e.do("POST", "/v1/tasks/"+first.ID.String()+"/fail", map[string]any{
		"fencing_token": first.FencingToken, "kind": "not_processed", "error": map[string]any{"message": "db busy"}}, nil, nil)
	second := e.poll("lookup")
	if second == nil || second.ID != first.ID || second.Attempt != 2 || second.FencingToken <= first.FencingToken {
		t.Fatalf("retry task = %+v", second)
	}
	e.do("POST", "/v1/tasks/"+second.ID.String()+"/complete", map[string]any{"fencing_token": second.FencingToken, "output": "ok"}, nil, nil)
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if s := e.steps(runID)["tool:1:toolu_r1"]; s.Attempt != 2 {
		t.Fatalf("attempt = %d", s.Attempt)
	}
}

func TestPermanentToolFailureReturnsToModel(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicToolUse("toolu_p1", "lookup", `{}`), anthropicText("could not"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{workerTool("lookup", true, nil)},
	}))
	task := e.poll("lookup")
	e.do("POST", "/v1/tasks/"+task.ID.String()+"/fail", map[string]any{
		"fencing_token": task.FencingToken, "kind": "permanent", "error": map[string]any{"code": "not_found", "message": "no such customer"}}, nil, nil)
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if !strings.Contains(model.body(1), "no such customer") || !strings.Contains(model.body(1), `"is_error":true`) {
		t.Fatalf("model body = %s", model.body(1))
	}
}

// A tool worker dies holding a non-idempotent task: the step goes UNKNOWN,
// the run suspends, and a human reconciles it.
func TestLostWorkerThenReconcile(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicToolUse("toolu_l", "charge", `{}`), anthropicText("charged"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{workerTool("charge", false, nil)},
	}))
	task := e.poll("charge")
	_ = task // the worker "dies": no heartbeat, no result
	r := e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
	if *r.SuspendReason != "reconciliation_required" || e.steps(runID)["tool:1:toolu_l"].Status != domain.StepUnknown {
		t.Fatalf("run = %+v", r)
	}
	if code := e.do("POST", "/v1/runs/"+runID.String()+"/resume", nil, nil, nil); code != 409 {
		t.Fatalf("resume of reconciliation run: %d", code)
	}
	code := e.do("POST", "/v1/runs/"+runID.String()+"/steps/tool:1:toolu_l/reconcile",
		map[string]any{"outcome": "completed", "output": map[string]any{"charge_id": "ch_1"}}, nil, nil)
	if code != 200 {
		t.Fatalf("reconcile: %d", code)
	}
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if !strings.Contains(model.body(1), "ch_1") {
		t.Fatalf("model did not get reconciled output: %s", model.body(1))
	}
}

func TestReconcileRetryRunsToolAgain(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newScripted(t, jsonReply(500, "boom"), jsonReply(200, `{"ok":true}`))
	model := newScripted(t, anthropicToolUse("toolu_rr", "get_customer", `{"id":"1"}`), anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{customerTool(tool.URL, false)},
	}))
	e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
	e.do("POST", "/v1/runs/"+runID.String()+"/steps/tool:1:toolu_rr/reconcile", map[string]any{"outcome": "retry"}, nil, nil)
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if tool.calls() != 2 {
		t.Fatalf("tool calls = %d", tool.calls())
	}
}

func TestApprovalApproveAndReject(t *testing.T) {
	for _, approve := range []bool{true, false} {
		t.Run(map[bool]string{true: "approve", false: "reject"}[approve], func(t *testing.T) {
			drainQueue(t)
			e := newEnv(t)
			tool := newScripted(t, jsonReply(200, `{"refund":"r_1"}`))
			model := newScripted(t, anthropicToolUse("toolu_a", "get_customer", `{"id":"9"}`), anthropicText("finished"))
			startLLMWorker(t, model.URL, "")
			gated := customerTool(tool.URL, true)
			gated["requires_approval"] = true
			runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "tools": []any{gated}}))

			r := e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
			if *r.SuspendReason != "approval_required" || tool.calls() != 0 {
				t.Fatalf("reason=%s calls=%d", *r.SuspendReason, tool.calls())
			}
			var list struct{ Data []store.Approval }
			e.do("GET", "/v1/approvals?status=pending&run_id="+runID.String(), nil, nil, &list)
			if len(list.Data) != 1 || list.Data[0].Tool != "get_customer" || string(list.Data[0].Input) != `{"id":"9"}` {
				t.Fatalf("approvals = %+v", list.Data)
			}
			decision := map[bool]string{true: "approve", false: "reject"}[approve]
			code := e.do("POST", "/v1/runs/"+runID.String()+"/approvals/"+list.Data[0].ID.String(),
				map[string]any{"decision": decision, "comment": "checked", "decided_by": "ana@example.com"}, nil, nil)
			if code != 200 {
				t.Fatalf("decide: %d", code)
			}
			e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
			if approve && tool.calls() != 1 {
				t.Fatalf("approved tool calls = %d", tool.calls())
			}
			if !approve {
				if tool.calls() != 0 || !strings.Contains(model.body(1), "rejected") {
					t.Fatalf("rejected: calls=%d body=%s", tool.calls(), model.body(1))
				}
			}
			e.do("GET", "/v1/approvals?run_id="+runID.String(), nil, nil, &list)
			if want := map[bool]string{true: "APPROVED", false: "REJECTED"}[approve]; list.Data[0].Status != want || *list.Data[0].DecidedBy != "ana@example.com" {
				t.Fatalf("approval = %+v", list.Data[0])
			}
		})
	}
}

func TestResumeAfterLimitWithNewLimits(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	agentID := e.fakeAgent(4, 0)
	var r store.Run
	e.do("POST", "/v1/runs", map[string]any{"agent_id": agentID, "input": map[string]any{}, "limits": map[string]any{"max_steps": 2}}, nil, &r)
	startWorker(t, fastConfig("resume-"+uuid.NewString()[:4], 1))
	e.waitStatus(r.ID, domain.RunSuspended, 5*time.Second)
	var resumed store.Run
	if code := e.do("POST", "/v1/runs/"+r.ID.String()+"/resume", map[string]any{"limits": map[string]any{"max_steps": 10}}, nil, &resumed); code != 200 {
		t.Fatalf("resume: %d", code)
	}
	if *resumed.Limits.MaxSteps != 10 {
		t.Fatalf("limits = %+v", resumed.Limits)
	}
	done := e.waitStatus(r.ID, domain.RunCompleted, 5*time.Second)
	if done.StepsCompleted != 4 {
		t.Fatalf("steps = %d", done.StepsCompleted)
	}
}

func TestRunByAgentName(t *testing.T) {
	e := newEnv(t)
	e.createAgent("by-name")
	var r store.Run
	if code := e.do("POST", "/v1/runs", map[string]any{"agent_name": "by-name", "input": map[string]any{}}, nil, &r); code != 201 {
		t.Fatalf("create by name: %d", code)
	}
}

func TestSSEStreamsUntilTerminal(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	runID, _ := e.createRun(e.fakeAgent(2, 50), "")
	startWorker(t, fastConfig("sse-"+uuid.NewString()[:4], 1))

	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/runs/"+runID.ID.String()+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Accept", "text/event-stream")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	var types []string
	var lastID string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			types = append(types, strings.TrimPrefix(line, "event: "))
		case strings.HasPrefix(line, "id: "):
			lastID = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			var ev events.Event
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
				t.Fatalf("bad data line %q", line)
			}
		}
	}
	if len(types) == 0 || types[0] != "RUN_CREATED" || types[len(types)-1] != "RUN_COMPLETED" {
		t.Fatalf("stream = %v", types)
	}
	if lastID != "9" {
		t.Fatalf("last id = %s (types %v)", lastID, types)
	}

	// Reconnecting after sequence 7 must deliver only the remaining journal tail.
	req, _ = http.NewRequest("GET", e.srv.URL+"/v1/runs/"+runID.ID.String()+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Last-Event-ID", "7")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var resumedIDs []string
	sc = bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if line := sc.Text(); strings.HasPrefix(line, "id: ") {
			resumedIDs = append(resumedIDs, strings.TrimPrefix(line, "id: "))
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(resumedIDs, ",") != "8,9" {
		t.Fatalf("resumed ids = %v, want [8 9]", resumedIDs)
	}
}

func TestSleepToolParksRunWithoutLease(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicToolUse("toolu_s", "sleep", `{"seconds":2}`), anthropicText("awake"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5",
		"tools": []any{map[string]any{"name": "sleep", "executor": map[string]any{"type": "sleep"}}},
	}))
	r := e.waitStatus(runID, domain.RunWaiting, 10*time.Second)
	if r.CompletedAt != nil || model.calls() != 1 {
		t.Fatalf("run = %+v calls=%d", r, model.calls())
	}
	var owner *string
	if err := st.Pool.QueryRow(context.Background(), `SELECT lease_owner FROM runs WHERE id = $1`, runID).Scan(&owner); err != nil || owner != nil {
		t.Fatalf("lease held while sleeping: %v %v", owner, err)
	}
	start := time.Now()
	e.waitStatus(runID, domain.RunCompleted, 15*time.Second)
	if time.Since(start) < time.Second || !strings.Contains(model.body(1), "slept_until") {
		t.Fatalf("woke too early (%s) or no result: %s", time.Since(start), model.body(1))
	}
}

// Two agents both have a tool named close_account, with different code. A
// worker serving one agent's tool must never receive the other's calls.
func TestWorkerTasksAreRoutedByAgent(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicToolUse("toolu_c", "close_account", `{"id":"42"}`))
	startLLMWorker(t, model.URL, "")
	var other store.Agent
	if code := e.do("POST", "/v1/agents", map[string]any{"name": "closer", "configuration": map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{workerTool("close_account", false, nil)}}}, nil, &other); code != 201 {
		t.Fatalf("create agent: %d", code)
	}
	runID := e.startRun(other.ID)

	var task store.Task
	poll := func(agent string, out any) int {
		return e.do("POST", "/v1/tasks/poll", map[string]any{"worker_id": "py-" + agent,
			"serves": map[string][]string{agent: {"close_account"}}, "wait_seconds": 2}, nil, out)
	}
	if code := poll("support", nil); code != http.StatusNoContent {
		t.Fatalf("a worker for agent support got closer's task: %d %+v", code, task)
	}
	if code := poll("closer", &task); code != 200 || task.RunID != runID || task.Agent != "closer" {
		t.Fatalf("closer's worker: %d %+v", code, task)
	}

	// The old request shape is refused with a message that says what changed.
	var body map[string]map[string]string
	code := e.do("POST", "/v1/tasks/poll", map[string]any{"worker_id": "old", "tools": []string{"close_account"}}, nil, &body)
	if code != 400 || !strings.Contains(body["error"]["message"], "serves") {
		t.Fatalf("legacy poll: %d %v", code, body)
	}
}

// A poll with max_tasks gets several tasks in one response, each with its own
// lease, and never more than asked; without max_tasks the response is one task.
func TestPollReturnsABatch(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	startLLMWorker(t, "http://127.0.0.1:1", "") // the script model needs no provider
	agent := e.llmAgent(map[string]any{
		"model": "script:batch", "tools": []any{workerTool("lookup", true, nil)},
		"script": []any{map[string]any{"tool_calls": []any{map[string]any{"name": "lookup", "input": map[string]any{}}}}, map[string]any{"text": "done"}},
	})
	runs := map[uuid.UUID]bool{}
	for range 4 {
		runs[e.startRun(agent)] = true
	}
	waitFor(t, 10*time.Second, "4 tasks queued", func() bool {
		var n int
		_ = st.Pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM tasks WHERE tenant_id = $1 AND status = 'PENDING'`, e.tenant).Scan(&n)
		return n == 4
	})

	var batch struct{ Tasks []store.Task }
	poll := map[string]any{"worker_id": "py-1", "serves": map[string][]string{"llm": {"lookup"}}, "wait_seconds": 1, "max_tasks": 3}
	if code := e.do("POST", "/v1/tasks/poll", poll, nil, &batch); code != 200 || len(batch.Tasks) != 3 {
		t.Fatalf("batch poll: %d, %d tasks", code, len(batch.Tasks))
	}
	single := e.poll("lookup") // the fourth, in the old shape
	if single == nil {
		t.Fatal("single poll got nothing")
	}
	seen := map[uuid.UUID]bool{}
	for _, task := range append(batch.Tasks, *single) {
		if seen[task.ID] || !runs[task.RunID] || task.FencingToken == 0 {
			t.Fatalf("bad task in batch: %+v", task)
		}
		seen[task.ID] = true
		if code := e.do("POST", "/v1/tasks/"+task.ID.String()+"/complete", map[string]any{"fencing_token": task.FencingToken, "output": 1}, nil, nil); code != 204 {
			t.Fatalf("complete: %d", code)
		}
	}
	for id := range runs {
		e.waitStatus(id, domain.RunCompleted, 10*time.Second)
	}
	if code := e.do("POST", "/v1/tasks/poll", poll, nil, nil); code != http.StatusNoContent {
		t.Fatalf("empty batch poll: %d", code)
	}
}
