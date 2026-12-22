package main

// The ttft scenario: how much later a client sees the first token of a reply
// through Sinuelo than if it had called the model itself. The model is a
// server in this process that speaks Anthropic's streaming protocol, so the
// real provider code runs and one clock times all of it:
//
//	added   create call → first step.delta at the client, less the model's own
//	        time to its first token. This is what the budget is about.
//	before  create call → the model got the request (create, claim, journal)
//	relay   the model wrote its first token → the client had it
//
// Runs are created by -ttft-concurrency clients, each waiting for a run to end
// before it creates the next.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// ttftBudget is the most Sinuelo may add to the time to first token, at p95.
const ttftBudget = 100 * time.Millisecond

type ttft struct {
	Concurrency int     `json:"concurrency"`
	ModelMS     float64 `json:"model_first_token_ms"`
	Added       dist    `json:"added"`
	Before      dist    `json:"before_model"`
	Relay       dist    `json:"relay"`
	NoDelta     int     `json:"runs_without_delta"` // the reply ended before any delta arrived
}

// ttftModel notes when each run's request reached it and when it wrote the
// first token.
type ttftModel struct {
	delay  time.Duration
	mu     sync.Mutex
	called map[int]time.Time
	wrote  map[int]time.Time
}

var ttftMessage = regexp.MustCompile(`ttft (\d+)`)

func (m *ttftModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	got := time.Now()
	body, _ := io.ReadAll(r.Body)
	found := ttftMessage.FindSubmatch(body)
	if found == nil {
		http.Error(w, "not a ttft run", http.StatusBadRequest)
		return
	}
	n, _ := strconv.Atoi(string(found[1]))
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(event, data string) {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		w.(http.Flusher).Flush()
	}
	send("message_start", `{"type":"message_start","message":{"id":"msg_bench","type":"message","role":"assistant","model":"claude-bench","content":[],"usage":{"input_tokens":10,"output_tokens":1}}}`)
	send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	time.Sleep(m.delay)
	m.mu.Lock()
	m.called[n], m.wrote[n] = got, time.Now()
	m.mu.Unlock()
	for i := range 10 {
		send("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"word "}}`)
		if i < 9 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	send("content_block_stop", `{"type":"content_block_stop","index":0}`)
	send("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}`)
	send("message_stop", `{"type":"message_stop"}`)
}

func runTTFT(ctx context.Context, st *store.Store, o options, concurrency int) result {
	log.Printf("case ttft: 1 worker, %d runs, %d at a time", o.ttftRuns, concurrency)
	model := &ttftModel{delay: o.ttftModelDelay, called: map[int]time.Time{}, wrote: map[int]time.Time{}}
	srv := httptest.NewServer(model)
	defer srv.Close()

	c := &bcase{opts: o, st: st, scenario: "ttft", tag: fmt.Sprintf("ttft-c%d", concurrency),
		env: []string{"ANTHROPIC_API_KEY=bench", "ANTHROPIC_BASE_URL=" + srv.URL}}
	c.tenant, c.key = createTenant(o, "bench-ttft-"+time.Now().Format("150405.000"))
	c.api = "http://127.0.0.1:" + freePort()
	cleanup = c.stopAll
	defer func() { c.stopAll(); cleanup = func() {} }()
	c.start("server")
	c.start("worker-0")
	c.waitHealthy()
	agentID := c.createAgent()

	cctx, stop := context.WithTimeout(ctx, o.timeout)
	defer stop()
	sent := make([]time.Time, o.ttftRuns)
	seen := make([]time.Time, o.ttftRuns) // the first delta
	creates := make([]float64, o.ttftRuns)
	begin := time.Now()
	var next atomic.Int64
	var wg sync.WaitGroup
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := int(next.Add(1)) - 1; i < o.ttftRuns; i = int(next.Add(1)) - 1 {
				var run struct{ ID string }
				sent[i] = time.Now()
				body := map[string]any{"agent_id": agentID, "input": map[string]any{"message": "ttft " + strconv.Itoa(i)}}
				if code := c.call("POST", "/v1/runs", body, &run); code >= 300 {
					fatalf("create run: HTTP %d", code)
				}
				creates[i] = ms(time.Since(sent[i]))
				seen[i] = c.follow(cctx, run.ID)
			}
		}()
	}
	wg.Wait()

	r := c.measure(ctx, time.Since(begin), creates)
	r.Scenario, r.Workers, r.Runs = fmt.Sprintf("ttft-c%d", concurrency), 1, o.ttftRuns
	t := &ttft{Concurrency: concurrency, ModelMS: ms(o.ttftModelDelay)}
	var added, before, relay []float64
	model.mu.Lock()
	defer model.mu.Unlock()
	for i := range o.ttftRuns {
		if seen[i].IsZero() || model.wrote[i].IsZero() {
			t.NoDelta++
			continue
		}
		added = append(added, ms(seen[i].Sub(sent[i])-model.wrote[i].Sub(model.called[i])))
		before = append(before, ms(model.called[i].Sub(sent[i])))
		relay = append(relay, ms(seen[i].Sub(model.wrote[i])))
	}
	t.Added, t.Before, t.Relay = percentiles(added), percentiles(before), percentiles(relay)
	r.TTFT = t
	log.Printf("  added to the first token: p50 %.0fms p95 %.0fms", t.Added.P50, t.Added.P95)
	return r
}

// follow reads a run's event stream to its end and returns when the first
// step.delta arrived, or zero.
func (c *bcase) follow(ctx context.Context, runID string) (first time.Time) {
	req, _ := http.NewRequestWithContext(ctx, "GET", c.api+"/v1/runs/"+runID+"/events?deltas=true", nil)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		fatalf("events of run %s: %v", runID, err)
	}
	defer res.Body.Close()
	lines := bufio.NewScanner(res.Body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		if first.IsZero() && lines.Text() == "event: step.delta" {
			first = time.Now()
		}
	}
	if err := lines.Err(); err != nil {
		fatalf("events of run %s: %v", runID, err)
	}
	return first
}

func printTTFT(t *ttft) {
	verdict := "within"
	if t.Added.P95 > ms(ttftBudget) {
		verdict = "OVER"
	}
	p := func(d dist) string { return fmt.Sprintf("%s/%s/%s", short(d.P50), short(d.P95), short(d.P99)) }
	fmt.Printf("          first token, p50/p95/p99 ms: added %s · before the model %s · relay %s (model %.0f ms)\n",
		p(t.Added), p(t.Before), p(t.Relay), t.ModelMS)
	fmt.Printf("          budget %d ms added at p95: %s\n", ttftBudget.Milliseconds(), verdict)
	if t.NoDelta > 0 {
		fmt.Printf("          ! %d runs ended before any delta arrived\n", t.NoDelta)
	}
}
