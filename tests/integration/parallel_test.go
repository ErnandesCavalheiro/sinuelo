package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/agent"
	"github.com/ErnandesCavalheiro/sinuelo/internal/chaos"
	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/engine"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/llm"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
	"github.com/ErnandesCavalheiro/sinuelo/internal/worker"
)

type call struct{ id, name, input string }

// anthropicToolUses is one reply asking for several calls.
func anthropicToolUses(calls ...call) func(w http.ResponseWriter) {
	blocks := make([]string, len(calls))
	for i, c := range calls {
		blocks[i] = fmt.Sprintf(`{"type":"tool_use","id":%q,"name":%q,"input":%s}`, c.id, c.name, c.input)
	}
	return jsonReply(200, `{"id":"msg_multi","type":"message","role":"assistant","model":"claude-opus-5-5","content":[`+
		strings.Join(blocks, ",")+`],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":100,"output_tokens":20}}`)
}

// toolServer answers HTTP tool calls with handle, keyed by the call's id, and
// records who was called and how many were in flight together.
type toolServer struct {
	*httptest.Server
	mu          sync.Mutex
	order       []string
	inflight    int
	maxInflight int
	handle      func(id string, n int, w http.ResponseWriter, r *http.Request)
	seen        map[string]int
}

func newToolServer(t *testing.T, handle func(id string, n int, w http.ResponseWriter, r *http.Request)) *toolServer {
	s := &toolServer{handle: handle, seen: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input struct {
				ID string `json:"id"`
			} `json:"input"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		id := req.Input.ID
		s.mu.Lock()
		s.order = append(s.order, id)
		s.seen[id]++
		n := s.seen[id]
		s.inflight++
		s.maxInflight = max(s.maxInflight, s.inflight)
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.inflight--
			s.mu.Unlock()
		}()
		if s.handle != nil {
			s.handle(id, n, w, r)
			return
		}
		fmt.Fprintf(w, `{"id":%q}`, id)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *toolServer) times(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[id]
}

func (s *toolServer) peak() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxInflight
}

func httpCall(id string) call { return call{"c_" + id, "get_customer", fmt.Sprintf(`{"id":%q}`, id)} }

func namedTool(name, url string, extra map[string]any) map[string]any {
	t := customerTool(url, false)
	t["name"] = name
	for k, v := range extra {
		t[k] = v
	}
	return t
}

func (e *env) count(run uuid.UUID, t events.Type) int {
	n := 0
	for _, ev := range e.journal(run) {
		if ev.Type == t {
			n++
		}
	}
	return n
}

func (e *env) approvals(run uuid.UUID, status string) []store.Approval {
	var list struct{ Data []store.Approval }
	e.do("GET", "/v1/approvals?run_id="+run.String()+"&status="+status, nil, nil, &list)
	return list.Data
}

func (e *env) decide(a store.Approval, decision string) {
	e.t.Helper()
	if code := e.do("POST", "/v1/runs/"+a.RunID.String()+"/approvals/"+a.ID.String(), map[string]any{"decision": decision}, nil, nil); code != 200 {
		e.t.Fatalf("decide: %d", code)
	}
}

// check runs the chaos invariants on the runs of this test.
func (e *env) check() {
	e.t.Helper()
	vs, err := chaos.Check(context.Background(), st, e.tenant, chaos.Options{Settled: true})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, v := range vs {
		e.t.Errorf("invariant violated: %s", v)
	}
}

// resultOrder is the call ids of the tool results in a request to the model.
func resultOrder(t *testing.T, body string) []string {
	t.Helper()
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range req.Messages {
		var blocks []struct {
			Type      string `json:"type"`
			ToolUseID string `json:"tool_use_id"`
		}
		_ = json.Unmarshal(m.Content, &blocks)
		for _, b := range blocks {
			if b.Type == "tool_result" {
				out = append(out, b.ToolUseID)
			}
		}
	}
	return out
}

func TestParallelHTTPCallsRunTogetherAndAnswerInCallOrder(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	var arrived sync.WaitGroup
	arrived.Add(3)
	tool := newToolServer(t, func(id string, _ int, w http.ResponseWriter, _ *http.Request) {
		arrived.Done()
		all := make(chan struct{})
		go func() { arrived.Wait(); close(all) }()
		select {
		case <-all: // only if the three are in flight at once
		case <-time.After(1500 * time.Millisecond):
			w.WriteHeader(400)
			return
		}
		// They finish in the reverse of the order they were asked in.
		time.Sleep(map[string]time.Duration{"a": 200, "b": 100, "c": 0}[id] * time.Millisecond)
		fmt.Fprintf(w, `{"id":%q}`, id)
	})
	model := newScripted(t, anthropicToolUses(httpCall("a"), httpCall("b"), httpCall("c")), anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "tools": []any{customerTool(tool.URL, false)}}))
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)

	if got := resultOrder(t, model.body(1)); !slices.Equal(got, []string{"c_a", "c_b", "c_c"}) {
		t.Fatalf("results sent in order %v", got)
	}
	for k, s := range e.steps(runID) {
		if s.Status != domain.StepCompleted {
			t.Errorf("%s is %s", k, s.Status)
		}
	}
	e.check()
}

func TestMaxParallelTools(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			drainQueue(t)
			e := newEnv(t)
			tool := newToolServer(t, func(id string, _ int, w http.ResponseWriter, _ *http.Request) {
				time.Sleep(60 * time.Millisecond)
				fmt.Fprintf(w, `{"id":%q}`, id)
			})
			model := newScripted(t, anthropicToolUses(httpCall("a"), httpCall("b"), httpCall("c"), httpCall("d"), httpCall("e")), anthropicText("done"))
			startLLMWorker(t, model.URL, "")
			runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "max_parallel_tools": limit,
				"tools": []any{customerTool(tool.URL, false)}}))
			e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
			if got := tool.peak(); got != limit {
				t.Fatalf("%d calls in flight at once, limit %d", got, limit)
			}
			if limit == 1 && !slices.Equal(tool.order, []string{"a", "b", "c", "d", "e"}) {
				t.Fatalf("order = %v", tool.order)
			}
			e.check()
		})
	}
}

// Three tool workers report at the same instant: one of them resumes the run.
func TestSimultaneousTaskResultsResumeOnce(t *testing.T) {
	for i := range 8 {
		t.Run(fmt.Sprint(i), func(t *testing.T) { // each round stops its worker
			drainQueue(t)
			e := newEnv(t)
			model := newScripted(t, anthropicToolUses(call{"w1", "lookup", `{}`}, call{"w2", "lookup", `{}`}, call{"w3", "lookup", `{}`}), anthropicText("done"))
			startLLMWorker(t, model.URL, "")
			runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "tools": []any{workerTool("lookup", false, nil)}}))

			tasks := []*store.Task{e.poll("lookup"), e.poll("lookup"), e.poll("lookup")}
			waitFor(t, 5*time.Second, "parked", func() bool { return e.run(runID).Status == domain.RunWaiting })
			var owner *string
			if err := st.Pool.QueryRow(context.Background(), `SELECT lease_owner FROM runs WHERE id = $1`, runID).Scan(&owner); err != nil || owner != nil {
				t.Fatalf("waiting run holds a lease: %v %v", owner, err)
			}
			if r := e.run(runID); *r.SuspendReason != "tools" {
				t.Fatalf("reason = %s", *r.SuspendReason)
			}
			var wg sync.WaitGroup
			for _, task := range tasks {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if code := e.do("POST", "/v1/tasks/"+task.ID.String()+"/complete", map[string]any{"fencing_token": task.FencingToken, "output": task.StepKey}, nil, nil); code != 204 {
						t.Errorf("complete: %d", code)
					}
				}()
			}
			wg.Wait()
			e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
			if n := e.count(runID, events.RunResumed); n != 1 || model.calls() != 2 {
				t.Fatalf("resumed %d times, model called %d times", n, model.calls())
			}
			if got := resultOrder(t, model.body(1)); !slices.Equal(got, []string{"w1", "w2", "w3"}) {
				t.Fatalf("results sent in order %v", got)
			}
			e.check()
		})
	}
}

// One reply with every kind of call. Two need approval: the others run first,
// each approval starts its call without the other, and the model is asked
// again only when all have ended.
func TestMixedCallsWithSeveralApprovals(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newToolServer(t, nil)
	model := newScripted(t, anthropicToolUses(
		call{"g1", "refund", `{"id":"g1"}`}, httpCall("plain"), call{"w", "lookup", `{}`},
		call{"s", "sleep", `{"seconds":0.3}`}, call{"g2", "refund", `{"id":"g2"}`}), anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "tools": []any{
		namedTool("refund", tool.URL, map[string]any{"requires_approval": true}), customerTool(tool.URL, false),
		workerTool("lookup", false, nil), map[string]any{"name": "sleep", "executor": map[string]any{"type": "sleep"}},
	}}))

	task := e.poll("lookup")
	waitFor(t, 5*time.Second, "approvals and the plain call", func() bool {
		return len(e.approvals(runID, "pending")) == 2 && tool.times("plain") == 1
	})
	r := e.waitStatus(runID, domain.RunSuspended, 5*time.Second)
	if *r.SuspendReason != "approval_required" || tool.times("g1")+tool.times("g2") != 0 {
		t.Fatalf("reason=%s", *r.SuspendReason)
	}
	e.do("POST", "/v1/tasks/"+task.ID.String()+"/complete", map[string]any{"fencing_token": task.FencingToken, "output": "found"}, nil, nil)
	if got := e.run(runID); got.Status != domain.RunSuspended {
		t.Fatalf("a task result resumed a run that needs approvals: %s", got.Status)
	}

	pending := e.approvals(runID, "pending")
	slices.SortFunc(pending, func(a, b store.Approval) int { return strings.Compare(a.StepKey, b.StepKey) })
	e.decide(pending[0], "approve")
	waitFor(t, 5*time.Second, "the approved call, with the other still pending", func() bool { return tool.times("g1") == 1 })
	waitFor(t, 5*time.Second, "suspended again", func() bool { return e.run(runID).Status == domain.RunSuspended })
	if tool.times("g2") != 0 || model.calls() != 1 {
		t.Fatalf("g2 ran %d times, model called %d times", tool.times("g2"), model.calls())
	}
	e.decide(pending[1], "reject")
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)

	if tool.times("g1") != 1 || tool.times("g2") != 0 || tool.times("plain") != 1 {
		t.Fatalf("calls: %v", tool.seen)
	}
	if got := resultOrder(t, model.body(1)); !slices.Equal(got, []string{"g1", "c_plain", "w", "s", "g2"}) {
		t.Fatalf("results sent in order %v", got)
	}
	if !strings.Contains(model.body(1), "slept_until") || !strings.Contains(model.body(1), "rejected") {
		t.Fatalf("model body = %s", model.body(1))
	}
	e.check()
}

// An ambiguous call does not disturb its siblings: they finish and are
// recorded, none runs twice, and only then does the run wait for a person.
func TestUnknownCallLetsSiblingsFinish(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newToolServer(t, func(id string, _ int, w http.ResponseWriter, _ *http.Request) {
		switch id {
		case "boom":
			w.WriteHeader(500)
		case "slow":
			time.Sleep(300 * time.Millisecond)
			fmt.Fprint(w, `{"ok":true}`)
		default:
			fmt.Fprint(w, `{"ok":true}`)
		}
	})
	model := newScripted(t, anthropicToolUses(httpCall("boom"), httpCall("slow"), httpCall("queued"), call{"w", "lookup", `{}`}), anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "max_parallel_tools": 2,
		"tools": []any{customerTool(tool.URL, false), workerTool("lookup", false, nil)}}))

	task := e.poll("lookup")
	r := e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
	if *r.SuspendReason != "reconciliation_required" {
		t.Fatalf("reason = %s", *r.SuspendReason)
	}
	steps := e.steps(runID)
	if steps["tool:1:c_boom"].Status != domain.StepUnknown || steps["tool:1:c_slow"].Status != domain.StepCompleted ||
		steps["tool:1:c_queued"].Status != domain.StepCompleted {
		t.Fatalf("steps = %+v", steps)
	}
	// The call still with a tool worker reports into the suspended run.
	if code := e.do("POST", "/v1/tasks/"+task.ID.String()+"/complete", map[string]any{"fencing_token": task.FencingToken, "output": "w-ok"}, nil, nil); code != 204 {
		t.Fatalf("complete: %d", code)
	}
	if e.run(runID).Status != domain.RunSuspended {
		t.Fatal("run resumed with a call still unknown")
	}
	if code := e.do("POST", "/v1/runs/"+runID.String()+"/steps/tool:1:c_boom/reconcile", map[string]any{"outcome": "completed", "output": "it did"}, nil, nil); code != 200 {
		t.Fatalf("reconcile: %d", code)
	}
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	for _, id := range []string{"boom", "slow", "queued"} {
		if tool.times(id) != 1 {
			t.Errorf("%s called %d times", id, tool.times(id))
		}
	}
	e.check()
}

func TestRetryOfOneCallDoesNotHoldTheOthers(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	var mu sync.Mutex
	done := map[string]time.Time{}
	tool := newToolServer(t, func(id string, n int, w http.ResponseWriter, _ *http.Request) {
		if id == "flaky" && n == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(429)
			return
		}
		if id == "slow" {
			time.Sleep(400 * time.Millisecond)
		}
		mu.Lock()
		done[id] = time.Now()
		mu.Unlock()
		fmt.Fprint(w, `{}`)
	})
	model := newScripted(t, anthropicToolUses(httpCall("flaky"), httpCall("slow"), httpCall("next")), anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	start := time.Now()
	runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "max_parallel_tools": 2,
		"tools": []any{customerTool(tool.URL, false)}}))
	r := e.waitStatus(runID, domain.RunWaiting, 3*time.Second)
	if *r.SuspendReason != "retry:tool:1:c_flaky" {
		t.Fatalf("reason = %s", *r.SuspendReason)
	}
	mu.Lock()
	others := len(done)
	mu.Unlock()
	if others != 2 {
		t.Fatalf("siblings done while one backs off = %d", others)
	}
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if tool.times("flaky") != 2 || done["flaky"].Sub(start) < 3*time.Second {
		t.Fatalf("flaky: %d calls, done after %s", tool.times("flaky"), done["flaky"].Sub(start))
	}
	e.check()
}

func TestMaxStepsAdmitsPartOfAReply(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newToolServer(t, nil)
	model := newScripted(t, anthropicToolUses(httpCall("a"), httpCall("b"), httpCall("c")), anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	agentID := e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "tools": []any{customerTool(tool.URL, false)}})
	var run store.Run
	e.do("POST", "/v1/runs", map[string]any{"agent_id": agentID, "input": map[string]any{"message": "go"}, "limits": map[string]any{"max_steps": 3}}, nil, &run)
	r := e.waitStatus(run.ID, domain.RunSuspended, 10*time.Second)
	if *r.SuspendReason != "limit_exceeded:max_steps" || r.StepsTotal != 3 || r.StepsCompleted != 3 || tool.times("c") != 0 {
		t.Fatalf("run = %+v", r)
	}
	if code := e.do("POST", "/v1/runs/"+run.ID.String()+"/resume", map[string]any{"limits": map[string]any{"max_steps": 10}}, nil, nil); code != 200 {
		t.Fatalf("resume: %d", code)
	}
	e.waitStatus(run.ID, domain.RunCompleted, 10*time.Second)
	if tool.times("a") != 1 || tool.times("b") != 1 || tool.times("c") != 1 {
		t.Fatalf("calls: %v", tool.seen)
	}
}

func TestCancelStopsEveryCallInProgress(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	stopped := make(chan string, 3)
	tool := newToolServer(t, func(id string, _ int, w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			stopped <- id
		case <-time.After(5 * time.Second):
		}
	})
	model := newScripted(t, anthropicToolUses(httpCall("a"), httpCall("b"), call{"w", "lookup", `{}`}))
	startLLMWorker(t, model.URL, "")
	a := e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "tools": []any{
		namedTool("get_customer", tool.URL, map[string]any{"executor": map[string]any{"type": "http", "url": tool.URL, "timeout_ms": 10000}}),
		workerTool("lookup", false, nil)}})
	runID := e.startRun(a)
	task := e.poll("lookup")
	waitFor(t, 5*time.Second, "both calls in flight", func() bool { return tool.times("a") == 1 && tool.times("b") == 1 })
	if code := e.do("POST", "/v1/runs/"+runID.String()+"/cancel", nil, nil, nil); code != 202 {
		t.Fatalf("cancel: %d", code)
	}
	e.waitStatus(runID, domain.RunCancelled, 5*time.Second)
	for range 2 {
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			t.Fatal("a call was not interrupted")
		}
	}
	for k, s := range e.steps(runID) {
		if !s.Status.Terminal() {
			t.Errorf("%s is %s", k, s.Status)
		}
	}
	if code := e.do("POST", "/v1/tasks/"+task.ID.String()+"/complete", map[string]any{"fencing_token": task.FencingToken}, nil, nil); code != 409 {
		t.Errorf("task of a cancelled run: %d", code)
	}
	e.check()
}

// The worker dies with several calls in flight: each is judged on its own.
// The one already recorded and the idempotent one are fine; only the
// non-idempotent one in flight is left to a person.
func TestCrashWithSeveralCallsRunning(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	tool := newToolServer(t, func(id string, n int, w http.ResponseWriter, r *http.Request) {
		if (id == "charge" || id == "read") && n == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		fmt.Fprint(w, `{}`)
	})
	model := newScripted(t, anthropicToolUses(httpCall("fast"), httpCall("charge"), call{"r", "read", `{"id":"read"}`}), anthropicText("done"))
	reg := agent.NewRegistry(llm.NewAnthropic("test-key", model.URL))
	eng := &engine.Engine{Store: st, Agents: reg, Logger: quiet}
	w1 := worker.New(fastConfig("crash-"+uuid.NewString()[:6], 2), st, eng, quiet)
	done := make(chan struct{})
	go func() { defer close(done); _ = w1.Run(context.Background()) }()

	long := map[string]any{"type": "http", "url": tool.URL, "timeout_ms": 10000}
	runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "tools": []any{
		namedTool("get_customer", tool.URL, map[string]any{"executor": long}),
		namedTool("read", tool.URL, map[string]any{"executor": long, "idempotent": true}),
	}}))
	waitFor(t, 5*time.Second, "one done, two in flight", func() bool {
		return e.steps(runID)["tool:1:c_fast"].Status == domain.StepCompleted && tool.times("charge") == 1 && tool.times("read") == 1
	})
	w1.Kill()
	<-done

	startLLMWorker(t, model.URL, "")
	r := e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
	if *r.SuspendReason != "reconciliation_required" {
		t.Fatalf("reason = %s", *r.SuspendReason)
	}
	steps := e.steps(runID)
	if steps["tool:1:c_charge"].Status != domain.StepUnknown || steps["tool:1:r"].Status != domain.StepCompleted {
		t.Fatalf("steps = %+v", steps)
	}
	if tool.times("fast") != 1 || tool.times("charge") != 1 || tool.times("read") != 2 {
		t.Fatalf("calls: %v", tool.seen)
	}
	e.do("POST", "/v1/runs/"+runID.String()+"/steps/tool:1:c_charge/reconcile", map[string]any{"outcome": "retry"}, nil, nil)
	e.waitStatus(runID, domain.RunCompleted, 10*time.Second)
	if tool.times("charge") != 2 {
		t.Fatalf("calls: %v", tool.seen)
	}
	e.check()
}
