package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

// mcpServer is a small MCP server: "search" answers, "fail" returns isError,
// "slow" answers after the tool's timeout the first time it is called.
type mcpServer struct {
	*httptest.Server
	mu    sync.Mutex
	calls map[string][]string // tool -> idempotency keys received
}

func newMCPServer(t *testing.T) *mcpServer {
	s := &mcpServer{calls: map[string][]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Name string
				Meta map[string]string `json:"_meta"`
			}
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		result := func(v string) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, v)
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			result(`{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"t","version":"1"}}`)
		case "tools/call":
			name := req.Params.Name
			s.mu.Lock()
			first := len(s.calls[name]) == 0
			s.calls[name] = append(s.calls[name], req.Params.Meta["sinuelo/idempotencyKey"])
			s.mu.Unlock()
			if strings.HasPrefix(name, "slow") && first {
				time.Sleep(600 * time.Millisecond)
			}
			if name == "fail" {
				result(`{"isError":true,"content":[{"type":"text","text":"no such order"}]}`)
				return
			}
			result(`{"content":[{"type":"text","text":"answer from ` + name + `"}]}`)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *mcpServer) keys(tool string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[tool]
}

func (s *mcpServer) tool(name string, extra map[string]any) map[string]any {
	t := map[string]any{
		"name": name, "description": name, "input_schema": map[string]any{"type": "object"},
		"executor": map[string]any{"type": "mcp", "url": s.URL, "timeout_ms": 300},
		"retry":    map[string]any{"max_attempts": 3, "initial_interval_ms": 10},
	}
	for k, v := range extra {
		t[k] = v
	}
	return t
}

func scriptCall(tools ...string) map[string]any {
	var calls []any
	for _, name := range tools {
		calls = append(calls, map[string]any{"name": name, "input": map[string]any{}})
	}
	return map[string]any{"tool_calls": calls}
}

// A run on MCP tools: an answer and an isError go back to the model, a tool
// that needs approval waits for it, and an idempotent tool that timed out is
// called again with the same key.
func TestMCPRun(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	s := newMCPServer(t)
	startLLMWorker(t, "", "")
	renamed := s.tool("docs_search", map[string]any{"requires_approval": true})
	renamed["executor"].(map[string]any)["tool"] = "docs.search"
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "script:mcp",
		"tools": []any{s.tool("fail", nil), s.tool("slow_read", map[string]any{"idempotent": true}), renamed},
		"script": []any{scriptCall("fail", "slow_read"), scriptCall("docs_search"),
			map[string]any{"text": "got: {{result}}"}},
	}))
	e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
	if n := len(s.keys("docs.search")); n != 0 {
		t.Fatalf("called %d times before approval", n)
	}
	var list struct{ Data []struct{ ID string } }
	e.do("GET", "/v1/approvals?status=pending&run_id="+runID.String(), nil, nil, &list)
	if len(list.Data) != 1 {
		t.Fatalf("approvals = %+v", list.Data)
	}
	e.do("POST", "/v1/runs/"+runID.String()+"/approvals/"+list.Data[0].ID, map[string]any{"decision": "approve"}, nil, nil)
	r := e.waitStatus(runID, domain.RunCompleted, 10*time.Second)

	if !strings.Contains(string(r.Output), "answer from docs.search") {
		t.Fatalf("output = %s", r.Output)
	}
	steps := e.steps(runID)
	failed := steps["tool:1:call_1_1"]
	if failed.Status != domain.StepFailed || failed.Attempt != 1 || !strings.Contains(string(failed.Error), "no such order") {
		t.Fatalf("isError step = %+v %s", failed, failed.Error)
	}
	keys := s.keys("slow_read")
	if len(keys) != 2 || keys[0] != keys[1] || keys[0] != runID.String()+":tool:1:call_1_2" {
		t.Fatalf("keys = %v", keys)
	}
}

// Without "idempotent", a timeout after the call was sent is never retried.
func TestMCPNonIdempotentTimeoutIsUnknown(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	s := newMCPServer(t)
	startLLMWorker(t, "", "")
	runID := e.startRun(e.llmAgent(map[string]any{
		"model": "script:mcp", "tools": []any{s.tool("slow_write", nil)},
		"script": []any{scriptCall("slow_write"), map[string]any{"text": "done"}},
	}))
	r := e.waitStatus(runID, domain.RunSuspended, 10*time.Second)
	if r.SuspendReason == nil || *r.SuspendReason != "reconciliation_required" {
		t.Fatalf("reason = %v", r.SuspendReason)
	}
	if st := e.steps(runID)["tool:1:call_1_1"]; st.Status != domain.StepUnknown || len(s.keys("slow_write")) != 1 {
		t.Fatalf("step=%s calls=%d", st.Status, len(s.keys("slow_write")))
	}
}
