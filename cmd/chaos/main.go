// Command chaos runs Sinuelo under real process failures and checks that no
// run is lost, no state is corrupted and no non-idempotent effect repeats.
//
//	go build -o bin/sinuelo ./cmd/sinuelo && go run ./cmd/chaos -duration 2m
//
// It starts the API server, several Go workers and external tool workers as
// separate processes, sends runs at them, and kills processes at random
// (TerminateProcess / SIGKILL: no shutdown hooks run). Optionally it restarts
// Postgres too. When the chaos stops it lets the system settle, reconciles
// steps left UNKNOWN using the effects ledger (as an operator would, by asking
// the downstream system), and checks the invariants.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/chaos"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "toolworker" {
		toolWorker(os.Args[2], os.Args[3], os.Args[4], os.Args[5])
		return
	}
	var (
		bin   = flag.String("bin", defaultBin(), "path to the sinuelo binary")
		dbURL = flag.String("db", envOr("SINUELO_CHAOS_DATABASE_URL", "postgres://sinuelo:sinuelo@localhost:55432/sinuelo_chaos?sslmode=disable"),
			"Postgres URL; use a database of its own: its workers serve every tenant in it (created if missing)")
		duration   = flag.Duration("duration", 90*time.Second, "how long to inject failures")
		runs       = flag.Int("runs", 60, "runs to create (spread over the first half)")
		workers    = flag.Int("workers", 3, "Go worker processes")
		toolers    = flag.Int("toolworkers", 2, "external tool worker processes")
		killEvery  = flag.Duration("kill-every", 3*time.Second, "average time between kills")
		killServer = flag.Bool("kill-server", true, "also kill the API server")
		pgEvery    = flag.Duration("pg-restart-every", 0, "restart Postgres (docker compose) this often; 0 = never")
		faults     = flag.Float64("faults", 0.15, "fault rate of the fake model and the effects server")
		settle     = flag.Duration("settle", 3*time.Minute, "max time to wait for runs to settle afterwards")
		sabotage   = flag.Bool("sabotage", false, "lie that charge/ship are idempotent; the harness must catch duplicate effects")
		logDir     = flag.String("logs", filepath.Join("bin", "chaos-logs"), "process logs")
	)
	flag.Parse()
	log.SetFlags(log.Ltime)
	ctx := context.Background()

	h := &harness{sabotage: *sabotage, bin: *bin, dbURL: *dbURL, logDir: *logDir, procs: map[string]*proc{}}
	cleanup = h.stopAll
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() { <-sig; log.Printf("interrupted; stopping processes"); h.stopAll(); os.Exit(130) }()
	must(os.MkdirAll(*logDir, 0o755))

	// The outside world: fake model and effects server, in this process.
	model := &fakeModel{faultRate: *faults, stats: map[string]int{}}
	fx := &effects{faultRate: *faults, idempotent: map[string]bool{"lookup": true, "fetch": true}, ledger: map[string]*effect{}, stats: map[string]int{}}
	h.modelURL = serve(model)
	h.effectsURL = serve(fx)

	must(store.EnsureDatabase(ctx, *dbURL))
	st, err := store.Open(ctx, *dbURL)
	must(err)
	must(store.Migrate(*dbURL))
	tc := exec.Command(*bin, "tenant", "create", "--name", "chaos-"+time.Now().Format("150405"))
	tc.Env = append(os.Environ(), "SINUELO_DATABASE_URL="+*dbURL)
	out, err := tc.Output()
	must(err)
	tenantID := uuid.MustParse(regexp.MustCompile(`tenant_id:\s+(\S+)`).FindStringSubmatch(string(out))[1])
	h.key = regexp.MustCompile(`api_key:\s+(\S+)`).FindStringSubmatch(string(out))[1]
	h.api = "http://127.0.0.1:" + freePort()

	h.start("server")
	for i := range *workers {
		h.start(fmt.Sprintf("worker-%d", i))
	}
	for i := range *toolers {
		h.start(fmt.Sprintf("toolworker-%d", i))
	}
	h.waitHealthy()
	agentID := h.createAgent()
	log.Printf("tenant %s, agent %s, api %s", tenantID, agentID, h.api)

	// Runs trickle in during the first half, with idempotency keys and retries
	// through server crashes: a retried create must not make a second run.
	stopChaos := make(chan struct{})
	var created atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		gap := *duration / 2 / time.Duration(max(*runs, 1))
		for i := range *runs {
			h.createRun(agentID, i)
			created.Add(1)
			time.Sleep(gap)
		}
	}()

	// A person who approves most calls and rejects some, at their own pace.
	decided := &sync.Map{}
	approverCtx, stopApprover := context.WithCancel(ctx)
	defer stopApprover()
	go h.approver(approverCtx, st, tenantID, decided)

	// Chaos.
	kills := map[string]int{}
	pgRestarts := 0
	go func() {
		<-time.After(*duration)
		close(stopChaos)
	}()
	nextPG := time.Now().Add(*pgEvery)
loop:
	for {
		select {
		case <-stopChaos:
			break loop
		case <-time.After(time.Duration(float64(*killEvery) * (0.5 + rand.Float64()))):
		}
		if *pgEvery > 0 && time.Now().After(nextPG) {
			log.Printf("chaos: restarting postgres")
			if err := exec.Command("docker", "compose", "restart", "postgres").Run(); err != nil {
				log.Printf("chaos: postgres restart failed: %v", err)
			}
			pgRestarts++
			nextPG = time.Now().Add(*pgEvery)
			continue
		}
		victims := h.names(func(n string) bool { return n != "server" || *killServer })
		v := victims[rand.IntN(len(victims))]
		if v == "server" && rand.IntN(3) != 0 { // the server dies less often
			continue
		}
		h.kill(v)
		kills[strings.TrimRight(v, "-0123456789")]++
		go func() {
			time.Sleep(time.Duration(300+rand.IntN(1700)) * time.Millisecond)
			h.start(v)
		}()
	}
	wg.Wait()
	time.Sleep(2 * time.Second) // let the last restarts land
	h.ensureAll()
	log.Printf("chaos over: %d runs created, kills %v, postgres restarts %d; settling", created.Load(), kills, pgRestarts)

	// Settle: wait for every run to rest, reconciling UNKNOWN steps from the
	// effects ledger.
	deadline := time.Now().Add(*settle)
	reconciled := map[string]string{}
	for {
		h.ensureAll()
		for _, u := range unknownSteps(ctx, st, tenantID) {
			if _, done := reconciled[u.runID+u.key]; done {
				continue
			}
			outcome := h.reconcile(u, fx)
			if outcome != "" {
				reconciled[u.runID+u.key] = outcome
			}
		}
		vs, err := chaos.Check(ctx, st, tenantID, chaos.Options{Settled: true})
		if err == nil && len(vs) == 0 && allTerminal(ctx, st, tenantID) {
			break
		}
		if time.Now().After(deadline) {
			log.Printf("settle timeout")
			break
		}
		time.Sleep(time.Second)
	}

	// Verdict.
	h.stopAll()
	vs, err := chaos.Check(ctx, st, tenantID, chaos.Options{Settled: true})
	must(err)
	fx.mu.Lock()
	for key, e := range fx.ledger {
		if !fx.idempotent[e.Tool] && e.Applied > 1 {
			runID, _ := uuid.Parse(strings.SplitN(key, ":", 2)[0])
			vs = append(vs, chaos.Violation{RunID: runID, Rule: "duplicate_effect", Info: fmt.Sprintf("%s applied %d times (step %s)", e.Tool, e.Applied, strings.SplitN(key, ":", 2)[1])})
		}
	}
	effectsTotal := len(fx.ledger)
	fx.mu.Unlock()
	var nRuns int
	must(st.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id = $1`, tenantID).Scan(&nRuns))
	if int64(nRuns) != created.Load() {
		vs = append(vs, chaos.Violation{Rule: "run_count", Info: fmt.Sprintf("%d runs in db, %d created", nRuns, created.Load())})
	}
	statuses := map[string]int{}
	rows, err := st.Pool.Query(ctx, `SELECT status, COUNT(*) FROM runs WHERE tenant_id = $1 GROUP BY status`, tenantID)
	must(err)
	for rows.Next() {
		var s string
		var n int
		must(rows.Scan(&s, &n))
		statuses[s] = n
	}
	var recovered, unknown int
	must(st.Pool.QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE e.event_type = 'RUN_RECOVERED'), COUNT(*) FILTER (WHERE e.event_type = 'STEP_UNKNOWN')
		FROM run_events e JOIN runs r ON r.id = e.run_id WHERE r.tenant_id = $1`, tenantID).Scan(&recovered, &unknown))

	fmt.Println()
	fmt.Println("==== Sinuelo chaos report ====")
	fmt.Printf("runs:            %d  %v\n", nRuns, statuses)
	fmt.Printf("kills:           %v  (postgres restarts: %d)\n", kills, pgRestarts)
	fmt.Printf("recoveries:      %d runs taken over after a crash\n", recovered)
	fmt.Printf("unknown steps:   %d, reconciled: %v\n", unknown, countValues(reconciled))
	approvals := map[string]int{}
	decided.Range(func(_, v any) bool { approvals[v.(string)]++; return true })
	var batches int
	must(st.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM (
			SELECT run_id, split_part(step_key, ':', 2) FROM steps s JOIN runs r ON r.id = s.run_id
			WHERE r.tenant_id = $1 AND s.type = 'TOOL_CALL' GROUP BY 1, 2 HAVING COUNT(*) > 1) b`, tenantID).Scan(&batches))
	fmt.Printf("parallel:        %d replies with several calls; approvals %v\n", batches, approvals)
	fmt.Printf("model faults:    %v\n", model.stats)
	fmt.Printf("effects:         %d distinct, faults %v\n", effectsTotal, fx.stats)
	fmt.Printf("violations:      %d\n", len(vs))
	for _, v := range vs {
		fmt.Println("  -", v)
	}
	if len(vs) > 0 {
		os.Exit(1) // processes already stopped above
	}
}

// ---- processes ----

type proc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

type harness struct {
	bin, dbURL, logDir, key, api, modelURL, effectsURL string
	sabotage                                           bool
	mu                                                 sync.Mutex
	procs                                              map[string]*proc
}

func (h *harness) start(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p, ok := h.procs[name]; ok {
		select {
		case <-p.done:
		default:
			return // still running
		}
	}
	env := append(os.Environ(),
		"SINUELO_DATABASE_URL="+h.dbURL,
		"SINUELO_HTTP_ADDR="+strings.TrimPrefix(h.api, "http://"),
		"SINUELO_WORKER_ID="+name+"-"+uuid.NewString()[:6],
		"SINUELO_LEASE_DURATION=3s", "SINUELO_HEARTBEAT_INTERVAL=1s", "SINUELO_POLL_INTERVAL=200ms",
		"SINUELO_SHUTDOWN_GRACE=2s", "SINUELO_TASK_LEASE=3s",
		"ANTHROPIC_API_KEY=chaos", "ANTHROPIC_BASE_URL="+h.modelURL,
	)
	var cmd *exec.Cmd
	switch {
	case name == "server":
		cmd = exec.Command(h.bin, "server")
	case strings.HasPrefix(name, "toolworker"):
		self, _ := os.Executable()
		cmd = exec.Command(self, "toolworker", h.api, h.key, h.effectsURL, name+"-"+uuid.NewString()[:6])
	default:
		cmd = exec.Command(h.bin, "worker")
	}
	cmd.Env = env
	f, err := os.OpenFile(filepath.Join(h.logDir, name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil { // not must: fatal would stop processes while we hold h.mu
		log.Printf("start %s: %v", name, err)
		return
	}
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		log.Printf("start %s: %v", name, err)
		f.Close()
		return
	}
	p := &proc{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); f.Close(); close(p.done) }()
	h.procs[name] = p
}

func (h *harness) kill(name string) {
	h.mu.Lock()
	p := h.procs[name]
	h.mu.Unlock()
	if p == nil {
		return
	}
	log.Printf("chaos: kill -9 %s (pid %d)", name, p.cmd.Process.Pid)
	_ = p.cmd.Process.Kill() // TerminateProcess on Windows, SIGKILL elsewhere
	<-p.done
}

func (h *harness) names(keep func(string) bool) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for n := range h.procs {
		if keep(n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func (h *harness) ensureAll() {
	for _, n := range h.names(func(string) bool { return true }) {
		h.start(n)
	}
}

func (h *harness) stopAll() {
	for _, n := range h.names(func(string) bool { return true }) {
		h.kill(n)
	}
}

// ---- API calls (retried through server crashes) ----

func (h *harness) call(method, path string, body any, headers map[string]string, out any) int {
	b, _ := json.Marshal(body)
	for attempt := 0; ; attempt++ {
		req, _ := http.NewRequest(method, h.api+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+h.key)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err == nil && res.StatusCode < 500 {
			raw, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if out != nil {
				_ = json.Unmarshal(raw, out)
			}
			return res.StatusCode
		}
		if err == nil {
			res.Body.Close()
		}
		if attempt > 120 {
			fatalf("%s %s: gave up: %v", method, path, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (h *harness) waitHealthy() {
	for range 100 {
		if res, err := http.Get(h.api + "/health"); err == nil && res.StatusCode == 200 {
			res.Body.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	fatal("server did not become healthy")
}

func (h *harness) createAgent() string {
	tool := func(name, executor string, idempotent bool) map[string]any {
		t := map[string]any{"name": name, "description": name,
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}},
			"idempotent":   idempotent || h.sabotage,
			"retry":        map[string]any{"max_attempts": 6, "initial_interval_ms": 100, "max_interval_ms": 1000},
		}
		if name == "refund" {
			t["requires_approval"] = true
		}
		if executor == "http" {
			t["executor"] = map[string]any{"type": "http", "url": h.effectsURL + "/tool/" + name, "timeout_ms": 2000}
		} else {
			t["executor"] = map[string]any{"type": "worker"}
		}
		return t
	}
	cfg := map[string]any{
		"model": "anthropic:claude-opus-5-5", "instructions": "chaos",
		"retry":                       map[string]any{"max_attempts": 8, "initial_interval_ms": 200, "max_interval_ms": 2000},
		"rate_limit_max_wait_seconds": 120, // injected 429/529 never end a run
		"max_parallel_tools":          3,   // fewer than some replies ask for: calls queue
		"tools": []any{tool("charge", "http", false), tool("refund", "http", false), tool("lookup", "http", true), tool("ship", "worker", false),
			tool("fetch", "worker", true), map[string]any{"name": "sleep", "executor": map[string]any{"type": "sleep"}}},
	}
	var a struct{ ID string }
	if code := h.call("POST", "/v1/agents", map[string]any{"name": "chaos", "configuration": cfg}, nil, &a); code >= 300 {
		fatalf("create agent: %d", code)
	}
	return a.ID
}

var allTools = []string{"charge", "refund", "lookup", "ship", "fetch", "sleep"}

func (h *harness) createRun(agentID string, i int) {
	plan := make([]string, 1+rand.IntN(3))
	for j := range plan {
		calls := make([]string, 1+rand.IntN(5))
		for k := range calls {
			calls[k] = allTools[rand.IntN(len(allTools))]
		}
		plan[j] = strings.Join(calls, "+")
	}
	nonce := fmt.Sprintf("r%03d%s", i, uuid.NewString()[:4])
	body := map[string]any{"agent_id": agentID, "input": map[string]any{
		"message": fmt.Sprintf("plan:%s nonce:%s", strings.Join(plan, ","), nonce)},
		"limits": map[string]any{"max_steps": 40}}
	if code := h.call("POST", "/v1/runs", body, map[string]string{"Idempotency-Key": nonce}, nil); code >= 300 {
		log.Printf("create run %d: %d", i, code)
	}
}

func (h *harness) approver(ctx context.Context, st *store.Store, tenantID uuid.UUID, decided *sync.Map) {
	for ctx.Err() == nil {
		time.Sleep(time.Duration(100+rand.IntN(400)) * time.Millisecond)
		pending, err := st.ListApprovals(ctx, tenantID, "pending", uuid.Nil, 200)
		if err != nil {
			continue
		}
		for _, a := range pending {
			if rand.IntN(2) == 0 {
				continue // decides the rest later, so some stay pending
			}
			decision := "approve"
			if rand.IntN(5) == 0 {
				decision = "reject"
			}
			// 409: a retried request after a crash lost the first answer.
			if code := h.call("POST", "/v1/runs/"+a.RunID.String()+"/approvals/"+a.ID.String(), map[string]any{"decision": decision}, nil, nil); code < 300 {
				decided.Store(a.ID, decision)
			}
		}
	}
}

type unknownStep struct{ runID, key, idemKey string }

func unknownSteps(ctx context.Context, st *store.Store, tenantID uuid.UUID) []unknownStep {
	rows, err := st.Pool.Query(ctx, `SELECT s.run_id, s.step_key, s.idempotency_key FROM steps s JOIN runs r ON r.id = s.run_id
		WHERE r.tenant_id = $1 AND s.status = 'UNKNOWN' AND r.status = 'SUSPENDED'`, tenantID)
	if err != nil {
		log.Printf("unknown steps: %v", err)
		return nil
	}
	defer rows.Close()
	var out []unknownStep
	for rows.Next() {
		var u unknownStep
		var id uuid.UUID
		if rows.Scan(&id, &u.key, &u.idemKey) == nil {
			u.runID = id.String()
			out = append(out, u)
		}
	}
	return out
}

// reconcile asks the downstream system (the ledger) what happened.
func (h *harness) reconcile(u unknownStep, fx *effects) string {
	body := map[string]any{"outcome": "retry"}
	if e, ok := fx.lookup(u.idemKey); ok && e.Applied > 0 {
		body = map[string]any{"outcome": "completed", "output": e.Output}
	}
	code := h.call("POST", "/v1/runs/"+u.runID+"/steps/"+u.key+"/reconcile", body, nil, nil)
	if code >= 300 {
		log.Printf("reconcile %s %s: %d", u.runID, u.key, code)
		return ""
	}
	return body["outcome"].(string)
}

func allTerminal(ctx context.Context, st *store.Store, tenantID uuid.UUID) bool {
	var open int
	err := st.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id = $1
		AND status NOT IN ('COMPLETED','FAILED','CANCELLED')`, tenantID).Scan(&open)
	return err == nil && open == 0
}

// ---- helpers ----

func serve(h http.Handler) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	go func() { _ = http.Serve(ln, h) }()
	return "http://" + ln.Addr().String()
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

func countValues(m map[string]string) map[string]int {
	out := map[string]int{}
	for _, v := range m {
		out[v]++
	}
	return out
}

func must(err error) {
	if err != nil {
		fatal(err)
	}
}

// cleanup stops every child process; set once the harness exists. Every exit
// path goes through it, so a failed run never leaves workers behind.
var cleanup = func() {}

func fatal(v ...any) {
	cleanup()
	log.Fatal(v...)
}

func fatalf(f string, v ...any) {
	cleanup()
	log.Fatalf(f, v...)
}
