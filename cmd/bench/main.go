// Command bench measures Sinuelo's throughput and latency on the real runtime:
// the API server and Go workers run as separate processes, as in production,
// against Postgres. The model is fake:echo or a script and the tools do no
// work, so what is measured is the runtime itself, not a model or a network.
//
//	make bench                          # the full matrix, report in docs/benchmark.md
//	go run ./cmd/bench -scenarios steps -workers 4 -runs 200
//
// Scenarios:
//
//	steps     runs of -steps model steps, no tools: overhead per step
//	tools     model → tool (SDK protocol, /v1/tasks/poll) → model: the tool round trip
//	approval  model → approval → tool → model, approved by the bench as soon as it appears
//	idle      one 1-step run every -idle-gap with one worker: latency at low load
//	ttft      what Sinuelo adds to the time to the first token of a reply, see ttft.go.
//	          Not in the default list.
//	long      one run of -long-steps steps on one worker: does a step get slower as
//	          the run grows? Not in the default list because it takes minutes.
//	fanout    model → one reply with -fanout-calls tool calls that take -tool-delay each →
//	          model. A run that runs them together takes about one delay, one that runs
//	          them in turn takes the sum. Variants: fanout-http and fanout-worker.
//	          Not in the default list: the time is mostly the tools' own.
//
//	go run ./cmd/bench -scenarios fanout -fanout-runs 5      # both variants
//	go run ./cmd/bench -scenarios long                       # all variants
//	go run ./cmd/bench -scenarios long -long-variants tiny   # one of them
//
// The long variants (-long-variants):
//
//	tiny    model steps with tiny outputs (the runtime alone)
//	4kb     model steps with 4 KB outputs (journal size)
//	agent   model → HTTP tool with a 4 KB result, repeated (conversation rebuild too)
//	worker  model → tool in an SDK-style worker, repeated: the run is released and
//	        claimed again for every tool call
//
// Each case gets a fresh tenant and freshly started workers. Latencies come
// from the timestamps the runtime itself writes (runs, steps, approvals), so
// the bench adds no clock of its own except for the create call.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

type options struct {
	bin, dbURL, logDir string
	steps              int
	longSteps          int
	idleRuns           int
	idleGap            time.Duration
	creators           int
	toolWorkers        int
	timeout            time.Duration
	poolMax            int
	batch              bool
	logLevel           string
	fanoutCalls        int
	fanoutRuns         int
	fanoutParallel     int
	toolDelay          time.Duration
	ttftRuns           int
	ttftModelDelay     time.Duration
}

func main() {
	var (
		o         options
		scenarios = flag.String("scenarios", "steps,tools,approval,idle", "comma-separated: steps, tools, approval, idle, long, fanout, ttft")
		workers   = flag.String("workers", "1,4,16", "comma-separated worker process counts")
		runs      = flag.String("runs", "200,1000", "comma-separated run counts per case")
		jsonOut   = flag.String("json", "", "write the results as JSON to this file")
		baseline  = flag.String("baseline", "", "JSON from an earlier run: exit 1 if steps/s of a matching case drops more than -max-regression")
		maxReg    = flag.Float64("max-regression", 0.20, "allowed drop in steps/s against -baseline (0.20 = 20%)")
	)
	flag.StringVar(&o.bin, "bin", defaultBin(), "path to the sinuelo binary")
	flag.StringVar(&o.dbURL, "db", envOr("SINUELO_BENCH_DATABASE_URL", "postgres://sinuelo:sinuelo@localhost:55432/sinuelo_bench?sslmode=disable"),
		"Postgres URL; use a database of its own: its workers serve every tenant in it (created if missing)")
	flag.StringVar(&o.logDir, "logs", filepath.Join("bin", "bench-logs"), "process logs")
	flag.IntVar(&o.steps, "steps", 5, "model steps per run in the steps scenario")
	flag.IntVar(&o.longSteps, "long-steps", 1000, "steps of the run in the long scenario")
	flag.IntVar(&o.fanoutCalls, "fanout-calls", 5, "tool calls in the reply of the fanout scenario")
	flag.IntVar(&o.fanoutRuns, "fanout-runs", 5, "runs in the fanout scenario")
	flag.IntVar(&o.fanoutParallel, "fanout-max-parallel", 0, "max_parallel_tools of the fanout agent; 0 = the runtime's default, 1 = one at a time")
	flag.DurationVar(&o.toolDelay, "tool-delay", 2*time.Second, "how long each tool call of the fanout scenario takes")
	longVariants := flag.String("long-variants", "tiny,4kb,agent,worker", "comma-separated variants of the long scenario")
	flag.IntVar(&o.ttftRuns, "ttft-runs", 200, "runs in each case of the ttft scenario")
	ttftConcurrency := flag.String("ttft-concurrency", "1,20", "comma-separated: runs at a time in the ttft scenario")
	flag.DurationVar(&o.ttftModelDelay, "ttft-model-delay", 300*time.Millisecond, "time the ttft scenario's model takes to its first token")
	flag.IntVar(&o.idleRuns, "idle-runs", 20, "runs in the idle scenario")
	flag.DurationVar(&o.idleGap, "idle-gap", 1500*time.Millisecond, "time between runs in the idle scenario")
	flag.IntVar(&o.creators, "creators", 16, "concurrent clients creating runs")
	flag.IntVar(&o.toolWorkers, "toolworkers", 4, "SDK-style tool workers (in this process) for tools/approval")
	flag.IntVar(&o.poolMax, "pool-max-conns", 0, "SINUELO_DB_MAX_CONNS for each server/worker process; 0 = default (max(4, CPUs))")
	flag.StringVar(&o.logLevel, "log-level", "warn", "SINUELO_LOG_LEVEL for server and workers; logs go to -logs, one file per case and process")
	flag.BoolVar(&o.batch, "batch", true, "tool workers fetch a task for every free slot per poll (max_tasks), as the SDKs do")
	flag.DurationVar(&o.timeout, "timeout", 10*time.Minute, "max time for one case to finish")
	flag.Parse()
	log.SetFlags(log.Ltime)

	if _, err := os.Stat(o.bin); err != nil {
		fatalf("sinuelo binary not found at %s: run `make build` or pass -bin", o.bin)
	}
	must(os.MkdirAll(o.logDir, 0o755))
	ctx := context.Background()
	must(store.EnsureDatabase(ctx, o.dbURL))
	st, err := store.Open(ctx, o.dbURL)
	must(err)
	must(store.Migrate(o.dbURL))

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() { <-sig; log.Printf("interrupted; stopping processes"); cleanup(); os.Exit(130) }()

	env := environment(ctx, st)
	var results []result
	for _, sc := range split(*scenarios) {
		if sc == "idle" { // one case: the point is low load
			results = append(results, runCase(ctx, st, o, sc, 1, o.idleRuns))
			continue
		}
		if sc == "long" { // one run, one worker: the point is the run's length
			for _, v := range split(*longVariants) {
				results = append(results, runCase(ctx, st, o, "long-"+v, 1, 1))
			}
			continue
		}
		if sc == "ttft" { // one worker: latency, not throughput
			for _, n := range ints(*ttftConcurrency) {
				results = append(results, runTTFT(ctx, st, o, n))
			}
			continue
		}
		if sc == "fanout" { // one worker: how the calls of one reply are scheduled
			for _, v := range []string{"http", "worker"} {
				results = append(results, runCase(ctx, st, o, "fanout-"+v, 1, o.fanoutRuns))
			}
			continue
		}
		for _, w := range ints(*workers) {
			for _, n := range ints(*runs) {
				results = append(results, runCase(ctx, st, o, sc, w, n))
			}
		}
	}

	report(env, results)
	if *jsonOut != "" {
		b, _ := json.MarshalIndent(map[string]any{"environment": env, "results": results}, "", "  ")
		must(os.WriteFile(*jsonOut, b, 0o644))
		log.Printf("results written to %s", *jsonOut)
	}
	if *baseline != "" && !compare(*baseline, results, *maxReg) {
		os.Exit(1)
	}
}

// ---- one case ----

type dist struct {
	P50 float64 `json:"p50_ms"`
	P95 float64 `json:"p95_ms"`
	P99 float64 `json:"p99_ms"`
}

type result struct {
	Scenario      string  `json:"scenario"`
	Workers       int     `json:"workers"`
	Runs          int     `json:"runs"`
	Completed     int     `json:"completed"`
	Failed        int     `json:"failed"`
	Steps         int     `json:"steps"`
	WallSeconds   float64 `json:"wall_seconds"`
	RunsPerSec    float64 `json:"runs_per_sec"`
	StepsPerSec   float64 `json:"steps_per_sec"`
	Create        dist    `json:"create"`          // POST /v1/runs, client side
	Queue         dist    `json:"queue"`           // created → started
	StepGap       dist    `json:"step_gap"`        // a step's end → the next step's start: runtime overhead
	StepDuration  dist    `json:"step_duration"`   // start → end of a step (tool steps: the full round trip)
	Total         dist    `json:"total"`           // created → completed
	AfterDecision *dist   `json:"after_decision"`  // approval decided → run completed
	TaskWait      *dist   `json:"task_wait"`       // tool task created → handed to a tool worker
	Poll          *dist   `json:"poll"`            // a poll that returned a task, client side
	SlotsFull     float64 `json:"tool_slots_full"` // share of polls that waited for a free slot first
	Stalled       int     `json:"stalled_runs"`    // runs that sat > 5 s between RUN_STARTED and their next event
	Logs          string  `json:"logs,omitempty"`  // this case's process logs, when it had stalled runs
	EventsPerRun  float64 `json:"events_per_run"`
	BytesPerRun   float64 `json:"journal_bytes_per_run"`
	MaxConns      int     `json:"pg_max_connections"`
	LockWaits     int     `json:"pg_lock_wait_samples"`
	Long          *long   `json:"long,omitempty"` // long scenarios only
	TTFT          *ttft   `json:"ttft,omitempty"` // the ttft scenario only
}

// long is how the time per step (one step's end to the next one's) changes
// over one run.
type long struct {
	Early   float64   `json:"early_p50_ms"`    // steps 2–50
	Late    float64   `json:"late_p50_ms"`     // the last 50 steps
	Ratio   float64   `json:"late_over_early"` // Late / Early
	Buckets []float64 `json:"bucket_p50_ms"`   // every 100 steps
}

func (r result) key() string { return fmt.Sprintf("%s/w%d/r%d", r.Scenario, r.Workers, r.Runs) }

func runCase(ctx context.Context, st *store.Store, o options, scenario string, workers, runs int) result {
	log.Printf("case %s: %d workers, %d runs", scenario, workers, runs)
	c := &bcase{opts: o, st: st, scenario: scenario, received: map[string]time.Time{},
		tag: fmt.Sprintf("%s-w%d-r%d", scenario, workers, runs)}
	c.tenant, c.key = createTenant(o, "bench-"+scenario+"-"+time.Now().Format("150405.000"))
	c.api = "http://127.0.0.1:" + freePort()
	cleanup = c.stopAll
	defer func() { c.stopAll(); cleanup = func() {} }()

	c.start("server")
	for i := range workers {
		c.start(fmt.Sprintf("worker-%d", i))
	}
	c.waitHealthy()
	agentID := c.createAgent()

	cctx, stop := context.WithCancel(ctx)
	defer stop()
	if scenario == "tools" || scenario == "approval" || scenario == "long-worker" || scenario == "fanout-worker" {
		for i := range o.toolWorkers {
			go c.toolWorker(cctx, fmt.Sprintf("bench-tools-%d", i))
		}
	}
	if scenario == "approval" {
		go c.approver(cctx)
	}
	samp := &sampler{}
	go samp.run(cctx, st, dbName(o.dbURL))

	begin := time.Now()
	creates := c.createRuns(agentID, runs)
	c.waitDone(ctx, runs)
	wall := time.Since(begin)
	stop()

	r := c.measure(ctx, wall, creates)
	if scenario == "tools" || scenario == "approval" {
		c.measureTasks(ctx, &r)
	}
	r.Scenario, r.Workers, r.Runs = scenario, workers, runs
	if strings.HasPrefix(scenario, "long-") {
		r.Long = c.measureLong(ctx)
		log.Printf("  per step p50: %.1fms (steps 2–50), %.1fms (last 50), ×%.2f", r.Long.Early, r.Long.Late, r.Long.Ratio)
	}
	r.MaxConns, r.LockWaits = samp.maxConns, samp.lockWaits
	log.Printf("  %.1f runs/s, %.1f steps/s, total p50 %.0fms p99 %.0fms", r.RunsPerSec, r.StepsPerSec, r.Total.P50, r.Total.P99)
	return r
}

type bcase struct {
	opts options
	st   *store.Store
	// tool worker measurements
	tmu       sync.Mutex
	polls     []float64
	received  map[string]time.Time
	slotWaits int
	pollCount int
	scenario  string
	tag       string // names this case's log files
	tenant    uuid.UUID
	key, api  string
	mu        sync.Mutex
	procs     []*exec.Cmd
	tool      *httptest.Server
	env       []string // more environment for server and workers
}

func (c *bcase) start(name string) {
	env := append(os.Environ(),
		"SINUELO_DATABASE_URL="+c.opts.dbURL,
		"SINUELO_DB_MAX_CONNS="+c.opts.poolEnv(),
		"SINUELO_HTTP_ADDR="+strings.TrimPrefix(c.api, "http://"),
		"SINUELO_WORKER_ID="+name+"-"+uuid.NewString()[:6],
		"SINUELO_LOG_FORMAT=json", "SINUELO_LOG_LEVEL="+c.opts.logLevel,
		"SINUELO_UI=off",
	)
	env = append(env, c.env...)
	var cmd *exec.Cmd
	if name == "server" {
		cmd = exec.Command(c.opts.bin, "server")
	} else {
		cmd = exec.Command(c.opts.bin, "worker")
	}
	cmd.Env = env
	f, err := os.Create(filepath.Join(c.opts.logDir, c.tag+"-"+name+".log"))
	must(err)
	cmd.Stdout, cmd.Stderr = f, f
	must(cmd.Start())
	go func() { _ = cmd.Wait(); f.Close() }()
	c.mu.Lock()
	c.procs = append(c.procs, cmd)
	c.mu.Unlock()
}

func (c *bcase) stopAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.procs {
		_ = p.Process.Kill()
	}
	c.procs = nil
	if c.tool != nil {
		c.tool.Close()
		c.tool = nil
	}
}

func (c *bcase) waitHealthy() {
	for range 150 {
		if res, err := http.Get(c.api + "/health"); err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	fatal("server did not become healthy; see " + c.opts.logDir)
}

// poolEnv is SINUELO_DB_MAX_CONNS for server and worker processes ("" = default).
func (o options) poolEnv() string {
	if o.poolMax <= 0 {
		return ""
	}
	return strconv.Itoa(o.poolMax)
}

const agentName = "bench"

func (c *bcase) createAgent() string {
	var cfg map[string]any
	tool := func(approval bool) map[string]any {
		return map[string]any{"name": "echo", "description": "Echo the input.",
			"input_schema":      map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "number"}}},
			"executor":          map[string]any{"type": "worker"},
			"idempotent":        true,
			"requires_approval": approval,
		}
	}
	call := func(n int) map[string]any {
		return map[string]any{"tool_calls": []any{map[string]any{"name": "echo", "input": map[string]any{"n": n}}}}
	}
	switch c.scenario {
	case "ttft":
		cfg = map[string]any{"model": "anthropic:claude-bench"}
	case "steps":
		cfg = map[string]any{"model": "fake:echo", "fake": map[string]any{"steps": c.opts.steps}}
	case "idle":
		cfg = map[string]any{"model": "fake:echo", "fake": map[string]any{"steps": 1}}
	case "tools":
		cfg = map[string]any{"model": "script:bench", "instructions": "bench", "tools": []any{tool(false)},
			"script": []any{call(1), call(2), map[string]any{"text": "done"}}}
	case "approval":
		cfg = map[string]any{"model": "script:bench", "instructions": "bench", "tools": []any{tool(true)},
			"script": []any{call(1), map[string]any{"text": "done"}}}
	case "fanout-http", "fanout-worker":
		var calls []any
		for i := range c.opts.fanoutCalls {
			calls = append(calls, map[string]any{"name": "echo", "input": map[string]any{"n": i}})
		}
		t := tool(false)
		if c.scenario == "fanout-http" {
			t["executor"] = map[string]any{"type": "http", "url": c.startTool()}
		}
		cfg = map[string]any{"model": "script:bench", "instructions": "bench", "tools": []any{t},
			"script": []any{map[string]any{"tool_calls": calls}, map[string]any{"text": "done"}}}
		if c.opts.fanoutParallel > 0 {
			cfg["max_parallel_tools"] = c.opts.fanoutParallel
		}
	case "long-tiny":
		cfg = map[string]any{"model": "fake:echo", "fake": map[string]any{"steps": c.opts.longSteps}}
	case "long-4kb":
		cfg = map[string]any{"model": "fake:echo", "fake": map[string]any{"steps": c.opts.longSteps, "output_bytes": 4096}}
	case "long-agent", "long-worker":
		// Each round is a model call and a tool call; the last reply ends it.
		var script []any
		for i := range c.opts.longSteps / 2 {
			script = append(script, call(i))
		}
		script = append(script, map[string]any{"text": "done"})
		t := tool(false)
		if c.scenario == "long-agent" {
			t["executor"] = map[string]any{"type": "http", "url": c.startTool()}
		}
		cfg = map[string]any{"model": "script:bench", "instructions": "bench", "tools": []any{t}, "script": script}
	default:
		fatalf("unknown scenario %q (steps, tools, approval, idle, long)", c.scenario)
	}
	var a struct{ ID string }
	if code := c.call("POST", "/v1/agents", map[string]any{"name": agentName, "configuration": cfg}, &a); code >= 300 {
		fatalf("create agent: HTTP %d", code)
	}
	return a.ID
}

// createRuns sends every run (spaced out in the idle scenario) and returns
// how long each create call took.
func (c *bcase) createRuns(agentID string, n int) []float64 {
	lat := make([]float64, n)
	body := func(i int) map[string]any {
		b := map[string]any{"agent_id": agentID, "input": map[string]any{"message": "bench " + strconv.Itoa(i)}}
		if strings.HasPrefix(c.scenario, "long-") {
			b["limits"] = map[string]any{"max_steps": 2 * c.opts.longSteps}
		}
		return b
	}
	one := func(i int) {
		t := time.Now()
		if code := c.call("POST", "/v1/runs", body(i), nil); code >= 300 {
			fatalf("create run: HTTP %d", code)
		}
		lat[i] = ms(time.Since(t))
	}
	if c.scenario == "idle" {
		for i := range n {
			one(i)
			time.Sleep(c.opts.idleGap)
		}
		return lat
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range c.opts.creators {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
				one(i)
			}
		}()
	}
	wg.Wait()
	return lat
}

func (c *bcase) waitDone(ctx context.Context, n int) {
	deadline := time.Now().Add(c.opts.timeout)
	for {
		var done int
		must(c.st.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id = $1 AND status IN ('COMPLETED','FAILED','CANCELLED')`, c.tenant).Scan(&done))
		if done >= n {
			return
		}
		if time.Now().After(deadline) {
			fatalf("case %s: only %d of %d runs finished after %s; see %s", c.scenario, done, n, c.opts.timeout, c.opts.logDir)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// measure reads the timestamps the runtime wrote.
func (c *bcase) measure(ctx context.Context, wall time.Duration, creates []float64) result {
	r := result{WallSeconds: wall.Seconds(), Create: percentiles(creates)}
	q := func(sql string, args ...any) []float64 {
		rows, err := c.st.Pool.Query(ctx, sql, append([]any{c.tenant}, args...)...)
		must(err)
		defer rows.Close()
		var out []float64
		for rows.Next() {
			var v float64
			must(rows.Scan(&v))
			out = append(out, v)
		}
		must(rows.Err())
		return out
	}
	must(c.st.Pool.QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE status = 'COMPLETED'), COUNT(*) FILTER (WHERE status = 'FAILED')
		FROM runs WHERE tenant_id = $1`, c.tenant).Scan(&r.Completed, &r.Failed))
	must(c.st.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM steps WHERE tenant_id = $1 AND status = 'COMPLETED'`, c.tenant).Scan(&r.Steps))
	r.RunsPerSec = float64(r.Completed) / wall.Seconds()
	r.StepsPerSec = float64(r.Steps) / wall.Seconds()

	r.Queue = percentiles(q(`SELECT EXTRACT(EPOCH FROM started_at - created_at) * 1000 FROM runs WHERE tenant_id = $1 AND started_at IS NOT NULL`))
	r.Total = percentiles(q(`SELECT EXTRACT(EPOCH FROM completed_at - created_at) * 1000 FROM runs WHERE tenant_id = $1 AND completed_at IS NOT NULL`))
	r.StepDuration = percentiles(q(`SELECT EXTRACT(EPOCH FROM completed_at - started_at) * 1000 FROM steps
		WHERE tenant_id = $1 AND completed_at IS NOT NULL AND started_at IS NOT NULL AND type <> 'APPROVAL'`))
	r.StepGap = percentiles(q(`SELECT g FROM (
			SELECT EXTRACT(EPOCH FROM started_at - LAG(completed_at) OVER (PARTITION BY run_id ORDER BY sequence)) * 1000 AS g
			FROM steps WHERE tenant_id = $1 AND type <> 'APPROVAL') s WHERE g >= 0`)) // calls that ran together have no gap
	if c.scenario == "approval" {
		d := percentiles(q(`SELECT EXTRACT(EPOCH FROM r.completed_at - a.decided_at) * 1000 FROM approvals a JOIN runs r ON r.id = a.run_id
			WHERE a.tenant_id = $1 AND a.decided_at IS NOT NULL AND r.completed_at IS NOT NULL`))
		r.AfterDecision = &d
	}
	// A worker holds a run from RUN_STARTED until its next event; nothing in
	// these scenarios should take seconds there. Seen once at 16 workers.
	must(c.st.Pool.QueryRow(ctx, `SELECT COUNT(DISTINCT run_id) FROM (
			SELECT run_id, event_type, created_at - LAG(created_at) OVER w AS gap, LAG(event_type) OVER w AS prev
			FROM run_events WHERE tenant_id = $1 WINDOW w AS (PARTITION BY run_id ORDER BY sequence)) e
		WHERE prev = 'RUN_STARTED' AND gap > INTERVAL '5 seconds'`, c.tenant).Scan(&r.Stalled))
	if r.Stalled > 0 {
		r.Logs = filepath.Join(c.opts.logDir, c.tag+"-*.log")
	}
	var events, bytes float64
	must(c.st.Pool.QueryRow(ctx, `SELECT COUNT(*)::float8, COALESCE(SUM(pg_column_size(e.*)), 0)::float8 FROM run_events e WHERE tenant_id = $1`, c.tenant).Scan(&events, &bytes))
	if n := float64(r.Completed + r.Failed); n > 0 {
		r.EventsPerRun, r.BytesPerRun = events/n, bytes/n
	}
	return r
}

// startTool serves a tool that answers with 4 KB, for the long-agent case and,
// after -tool-delay, the fanout one.
func (c *bcase) startTool() string {
	body, _ := json.Marshal(map[string]string{"result": strings.Repeat("x", 4096)})
	var delay time.Duration
	if strings.HasPrefix(c.scenario, "fanout-") {
		delay = c.opts.toolDelay
	}
	c.tool = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	return c.tool.URL
}

// measureLong reads the time between consecutive steps of the case's one run.
func (c *bcase) measureLong(ctx context.Context) *long {
	rows, err := c.st.Pool.Query(ctx, `SELECT g FROM (
			SELECT sequence, (EXTRACT(EPOCH FROM completed_at - LAG(completed_at) OVER (ORDER BY sequence)) * 1000)::float8 AS g
			FROM steps WHERE tenant_id = $1) s WHERE g IS NOT NULL ORDER BY sequence`, c.tenant)
	must(err)
	defer rows.Close()
	var gaps []float64 // gaps[i] is the time step i+2 took
	for rows.Next() {
		var v float64
		must(rows.Scan(&v))
		gaps = append(gaps, v)
	}
	must(rows.Err())
	if len(gaps) < 100 {
		fatalf("long: only %d steps to measure; use -long-steps 100 or more", len(gaps))
	}
	l := &long{Early: percentiles(gaps[:49]).P50, Late: percentiles(gaps[len(gaps)-50:]).P50}
	l.Ratio = l.Late / l.Early
	for i := 0; i+50 <= len(gaps); i += 100 {
		l.Buckets = append(l.Buckets, percentiles(gaps[i:min(i+100, len(gaps))]).P50)
	}
	return l
}

// measureTasks compares when each task reached a tool worker (this
// process's clock) with when the runtime created it (Postgres's clock),
// correcting for the offset between the two.
func (c *bcase) measureTasks(ctx context.Context, r *result) {
	offset := clockOffset(ctx, c.st)
	rows, err := c.st.Pool.Query(ctx, `SELECT id::text, created_at FROM tasks WHERE tenant_id = $1`, c.tenant)
	must(err)
	defer rows.Close()
	c.tmu.Lock()
	defer c.tmu.Unlock()
	var waits []float64
	for rows.Next() {
		var id string
		var created time.Time
		must(rows.Scan(&id, &created))
		if got, ok := c.received[id]; ok {
			waits = append(waits, ms(got.Add(offset).Sub(created)))
		}
	}
	w, p := percentiles(waits), percentiles(c.polls)
	r.TaskWait, r.Poll = &w, &p
	if c.pollCount > 0 {
		r.SlotsFull = float64(c.slotWaits) / float64(c.pollCount)
	}
}

// clockOffset is Postgres's clock minus this process's, from the fastest of
// a few round trips.
func clockOffset(ctx context.Context, st *store.Store) time.Duration {
	best, off := time.Hour, time.Duration(0)
	for range 10 {
		t0 := time.Now()
		var db time.Time
		must(st.Pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&db))
		rtt := time.Since(t0)
		if rtt < best {
			best, off = rtt, db.Sub(t0.Add(rtt/2))
		}
	}
	return off
}

// ---- tool worker and approver (the SDK side, in this process) ----

func (c *bcase) toolWorker(ctx context.Context, id string) {
	client := &http.Client{Timeout: 30 * time.Second}
	post := func(path string, body any) (int, []byte) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, "POST", c.api+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+c.key)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return 0, nil
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, raw
	}
	const slots = 16
	sem := make(chan struct{}, slots)
	type task struct {
		ID           string          `json:"id"`
		Input        json.RawMessage `json:"input"`
		FencingToken int64           `json:"fencing_token"`
	}
	for ctx.Err() == nil {
		select {
		case sem <- struct{}{}:
		default: // every slot busy: this wait is tool-worker capacity
			c.tmu.Lock()
			c.slotWaits++
			c.tmu.Unlock()
			sem <- struct{}{}
		}
		free := 1
		if c.opts.batch { // like the SDKs: one poll for every free slot
			for len(sem) < slots {
				sem <- struct{}{}
				free++
			}
		}
		body := map[string]any{"worker_id": id, "serves": map[string][]string{agentName: {"echo"}}, "wait_seconds": 5}
		if c.opts.batch {
			body["max_tasks"] = free
		}
		t0 := time.Now()
		code, raw := post("/v1/tasks/poll", body)
		var tasks []task
		if code == 200 {
			if c.opts.batch {
				var b struct{ Tasks []task }
				_ = json.Unmarshal(raw, &b)
				tasks = b.Tasks
			} else {
				var t task
				if json.Unmarshal(raw, &t) == nil {
					tasks = []task{t}
				}
			}
		}
		for range free - len(tasks) {
			<-sem
		}
		if len(tasks) == 0 {
			if code != 200 && code != 204 && ctx.Err() == nil {
				time.Sleep(200 * time.Millisecond)
			}
			continue
		}
		now := time.Now()
		c.tmu.Lock()
		c.polls = append(c.polls, ms(now.Sub(t0)))
		for _, t := range tasks {
			c.received[t.ID] = now
		}
		c.pollCount++
		c.tmu.Unlock()
		for _, t := range tasks {
			go func() {
				defer func() { <-sem }()
				if c.scenario == "fanout-worker" {
					time.Sleep(c.opts.toolDelay)
				}
				post("/v1/tasks/"+t.ID+"/complete", map[string]any{"fencing_token": t.FencingToken, "output": t.Input})
			}()
		}
	}
}

// approver approves each approval as soon as it appears, the way a person
// with a webhook and no hesitation would.
func (c *bcase) approver(ctx context.Context) {
	seen := map[uuid.UUID]bool{}
	for ctx.Err() == nil {
		rows, err := c.st.Pool.Query(ctx, `SELECT id, run_id FROM approvals WHERE tenant_id = $1 AND status = 'PENDING'`, c.tenant)
		if err == nil {
			type pending struct{ id, run uuid.UUID }
			var ps []pending
			for rows.Next() {
				var p pending
				if rows.Scan(&p.id, &p.run) == nil && !seen[p.id] {
					ps = append(ps, p)
				}
			}
			rows.Close()
			var wg sync.WaitGroup
			for _, p := range ps {
				seen[p.id] = true
				wg.Add(1)
				go func() {
					defer wg.Done()
					c.call("POST", "/v1/runs/"+p.run.String()+"/approvals/"+p.id.String(), map[string]any{"decision": "approve", "decided_by": "bench"}, nil)
				}()
			}
			wg.Wait()
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ---- Postgres sampling ----

type sampler struct{ maxConns, lockWaits int }

func (s *sampler) run(ctx context.Context, st *store.Store, db string) {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var conns, locks int
		if st.Pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE wait_event_type = 'Lock') FROM pg_stat_activity WHERE datname = $1`, db).Scan(&conns, &locks) == nil {
			s.maxConns = max(s.maxConns, conns)
			s.lockWaits += locks
		}
	}
}

// ---- report ----

type envInfo struct {
	Date     string `json:"date"`
	OS       string `json:"os"`
	CPUs     int    `json:"cpus"`
	Go       string `json:"go"`
	Postgres string `json:"postgres"`
	Commit   string `json:"commit"`
}

func environment(ctx context.Context, st *store.Store) envInfo {
	e := envInfo{Date: time.Now().Format("2006-01-02"), OS: runtime.GOOS + "/" + runtime.GOARCH, CPUs: runtime.NumCPU(), Go: runtime.Version()}
	_ = st.Pool.QueryRow(ctx, `SHOW server_version`).Scan(&e.Postgres)
	if out, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output(); err == nil {
		e.Commit = strings.TrimSpace(string(out))
	}
	return e
}

func report(e envInfo, rs []result) {
	fmt.Println()
	fmt.Println("==== Sinuelo benchmark ====")
	fmt.Printf("%s · %s · %d CPUs · %s · Postgres %s · commit %s\n\n", e.Date, e.OS, e.CPUs, e.Go, e.Postgres, e.Commit)
	fmt.Printf("%-11s %3s %5s  %8s %8s  %-17s %-17s %-17s %-17s  %6s %7s %5s %5s\n",
		"scenario", "wkr", "runs", "runs/s", "steps/s", "queue p50/p99", "step gap p50/p99", "step p50/p99", "total p50/p99", "ev/run", "B/run", "conns", "locks")
	for _, r := range rs {
		fmt.Printf("%-11s %3d %5d  %8.1f %8.1f  %-17s %-17s %-17s %-17s  %6.1f %7.0f %5d %5d\n",
			r.Scenario, r.Workers, r.Runs, r.RunsPerSec, r.StepsPerSec, pp(r.Queue), pp(r.StepGap), pp(r.StepDuration), pp(r.Total),
			r.EventsPerRun, r.BytesPerRun, r.MaxConns, r.LockWaits)
		if r.Stalled > 0 {
			fmt.Printf("          ! %d runs sat > 5 s after RUN_STARTED; logs: %s\n", r.Stalled, r.Logs)
		}
		if l := r.Long; l != nil {
			fmt.Printf("          per step p50: %s ms (steps 2–50) → %s ms (last 50), ×%.2f · by 100 steps:", short(l.Early), short(l.Late), l.Ratio)
			for _, b := range l.Buckets {
				fmt.Printf(" %s", short(b))
			}
			fmt.Println()
		}
		if r.Failed > 0 {
			fmt.Printf("          ! %d runs failed\n", r.Failed)
		}
		if r.TTFT != nil {
			printTTFT(r.TTFT)
		}
		if r.AfterDecision != nil {
			fmt.Printf("          approval decided → completed: %s\n", pp(*r.AfterDecision))
		}
		if r.TaskWait != nil {
			fmt.Printf("          task created → at a tool worker: %s · poll with a task: %s · polls that waited for a free slot: %.0f%%\n",
				pp(*r.TaskWait), pp(*r.Poll), r.SlotsFull*100)
		}
	}
	fmt.Println("\nTimes in ms. queue: created → started. step gap: a step's end → the next one's start.")
}

func compare(path string, rs []result, maxReg float64) bool {
	raw, err := os.ReadFile(path)
	must(err)
	var base struct{ Results []result }
	must(json.Unmarshal(raw, &base))
	old := map[string]result{}
	for _, r := range base.Results {
		old[r.key()] = r
	}
	ok := true
	fmt.Println()
	for _, r := range rs {
		b, found := old[r.key()]
		if !found || b.StepsPerSec == 0 {
			continue
		}
		change := r.StepsPerSec/b.StepsPerSec - 1
		mark := "ok"
		if change < -maxReg {
			mark, ok = "REGRESSION", false
		}
		fmt.Printf("%-22s steps/s %8.1f → %8.1f (%+.0f%%)  %s\n", r.key(), b.StepsPerSec, r.StepsPerSec, change*100, mark)
	}
	return ok
}

// ---- helpers ----

func percentiles(v []float64) dist {
	if len(v) == 0 {
		return dist{}
	}
	s := slices.Clone(v)
	sort.Float64s(s)
	at := func(p float64) float64 { return s[min(len(s)-1, int(p*float64(len(s))))] }
	return dist{P50: at(0.50), P95: at(0.95), P99: at(0.99)}
}

func pp(d dist) string { return fmt.Sprintf("%s/%s", short(d.P50), short(d.P99)) }

func short(v float64) string {
	if v >= 10000 {
		return fmt.Sprintf("%.1fs", v/1000)
	}
	if v >= 100 {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.1f", v)
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func (c *bcase) call(method, path string, body any, out any) int {
	b, _ := json.Marshal(body)
	for attempt := 0; ; attempt++ {
		req, _ := http.NewRequest(method, c.api+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+c.key)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			raw, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode < 500 || attempt >= 5 {
				if out != nil {
					_ = json.Unmarshal(raw, out)
				}
				return res.StatusCode
			}
		} else if attempt >= 5 {
			fatalf("%s %s: %v", method, path, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func createTenant(o options, name string) (uuid.UUID, string) {
	cmd := exec.Command(o.bin, "tenant", "create", "--name", name)
	cmd.Env = append(os.Environ(), "SINUELO_DATABASE_URL="+o.dbURL, "SINUELO_LOG_FORMAT=json")
	out, err := cmd.Output()
	if err != nil {
		fatalf("tenant create: %v\n%s", err, out)
	}
	id := regexp.MustCompile(`tenant_id:\s+(\S+)`).FindStringSubmatch(string(out))
	key := regexp.MustCompile(`api_key:\s+(\S+)`).FindStringSubmatch(string(out))
	if id == nil || key == nil {
		fatalf("tenant create: unexpected output:\n%s", out)
	}
	return uuid.MustParse(id[1]), key[1]
}

func dbName(url string) string {
	s := url[strings.LastIndex(url, "/")+1:]
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[:i]
	}
	return s
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func ints(s string) []int {
	var out []int
	for _, p := range split(s) {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 {
			fatalf("not a positive number: %q", p)
		}
		out = append(out, n)
	}
	return out
}

func freePort() string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	defer ln.Close()
	return fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
}

func defaultBin() string {
	if runtime.GOOS == "windows" {
		return filepath.Join("bin", "sinuelo.exe")
	}
	return filepath.Join("bin", "sinuelo")
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

var cleanup = func() {}

func must(err error) {
	if err != nil {
		fatal(err)
	}
}

func fatal(v ...any) {
	cleanup()
	log.Fatal(v...)
}

func fatalf(f string, v ...any) {
	cleanup()
	log.Fatalf(f, v...)
}
