package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

// Text that is valid JSON and that Postgres refuses to store.
const unstorable = `{"name":"Car\u0000la","half":"\ud83d","bytes":"` + "\xff" + `","path":"C:\\u0000"}`

// post sends a body as it is: json.Marshal would clean it.
func (e *env) post(path, body string) int {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func checkStored(t *testing.T, output, modelBody string) {
	t.Helper()
	for _, want := range []string{"Car\ufffdla", "\"half\": \"\ufffd\"", "\"bytes\": \"\ufffd\"", `C:\\u0000`} {
		if !strings.Contains(output, want) {
			t.Errorf("stored output %s has no %s", output, want)
		}
	}
	if !strings.Contains(modelBody, "Car\ufffdla") {
		t.Errorf("the model did not get the output: %s", modelBody)
	}
}

func TestToolResultPostgresCannotStore(t *testing.T) {
	for _, idempotent := range []bool{false, true} {
		// A subtest, so that its worker stops before the next one starts.
		t.Run(fmt.Sprintf("idempotent=%v", idempotent), func(t *testing.T) {
			drainQueue(t)
			var calls atomic.Int32
			tool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				_, _ = io.WriteString(w, unstorable)
			}))
			defer tool.Close()
			e := newEnv(t)
			model := newScripted(t, anthropicToolUse("toolu_n", "get_customer", `{"id":"a\u0000b"}`), anthropicText("ok"))
			startLLMWorker(t, model.URL, "")
			id := e.startRun(e.llmAgent(map[string]any{
				"model": "anthropic:claude-opus-5-5", "tools": []any{customerTool(tool.URL, idempotent)},
			}))
			e.waitStatus(id, domain.RunCompleted, 10*time.Second)
			if n := calls.Load(); n != 1 {
				t.Errorf("tool called %d times", n)
			}
			checkStored(t, string(e.steps(id)["tool:1:toolu_n"].Output), model.body(1))
		})
	}
}

func TestTaskResultPostgresCannotStore(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicToolUse("toolu_n", "lookup", `{}`), anthropicText("ok"))
	startLLMWorker(t, model.URL, "")
	id := e.startRun(e.llmAgent(map[string]any{
		"model": "anthropic:claude-opus-5-5", "tools": []any{workerTool("lookup", false, nil)},
	}))
	task := e.poll("lookup")
	body := `{"fencing_token":` + strconv.FormatInt(task.FencingToken, 10) + `,"output":` + unstorable + `}`
	if code := e.post("/v1/tasks/"+task.ID.String()+"/complete", body); code != 204 {
		t.Fatalf("complete: %d", code)
	}
	e.waitStatus(id, domain.RunCompleted, 10*time.Second)
	checkStored(t, string(e.steps(id)["tool:1:toolu_n"].Output), model.body(1))
}

// What clients send is treated the same, in columns outside the journal too.
func TestRequestsPostgresCannotStore(t *testing.T) {
	e := newEnv(t)
	e.noWorker = true
	a := e.createAgent("echo")
	if code := e.post("/v1/runs", `{"agent_id":"`+a.ID.String()+`","input":`+unstorable+`}`); code != 201 {
		t.Errorf("create run: %d", code)
	}
	if code := e.post("/v1/agents", `{"name":"n\u0000","configuration":{"model":"fake:echo","instructions":"a\u0000b"}}`); code != 201 {
		t.Errorf("create agent: %d", code)
	}
}
