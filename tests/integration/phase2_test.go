package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/agent"
	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/engine"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
	"github.com/ErnandesCavalheiro/sinuelo/internal/worker"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fastConfig keeps failure-detection windows short so tests stay quick.
func fastConfig(id string, conc int) worker.Config {
	return worker.Config{
		ID: id, Concurrency: conc,
		PollInterval: 20 * time.Millisecond, MaxPollInterval: 100 * time.Millisecond,
		LeaseDuration: 800 * time.Millisecond, HeartbeatInterval: 100 * time.Millisecond,
		ReaperInterval: 100 * time.Millisecond, ShutdownGrace: 5 * time.Second,
	}
}

type runningWorker struct {
	w      *worker.Worker
	cancel context.CancelFunc
	done   chan struct{}
}

func startWorker(t *testing.T, cfg worker.Config) *runningWorker {
	t.Helper()
	eng := &engine.Engine{Store: st, Agents: agent.NewRegistry(), Logger: quiet}
	w := worker.New(cfg, st, eng, quiet)
	ctx, cancel := context.WithCancel(context.Background())
	rw := &runningWorker{w: w, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(rw.done)
		if err := w.Run(ctx); err != nil {
			t.Errorf("worker %s: %v", cfg.ID, err)
		}
	}()
	t.Cleanup(rw.stop)
	return rw
}

// stop shuts down gracefully and waits.
func (r *runningWorker) stop() {
	r.cancel()
	<-r.done
}

// crash kills the worker without releasing anything.
func (r *runningWorker) crash() {
	r.w.Kill()
	<-r.done
}

// drainQueue completes stray PENDING runs left by earlier tests so each test
// only measures its own runs.
func drainQueue(t *testing.T) {
	t.Helper()
	_, err := st.Pool.Exec(context.Background(), `
		UPDATE runs SET available_at = 'infinity' WHERE status IN ('PENDING','RUNNING','WAITING')`)
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) fakeAgent(steps, delayMS int) uuid.UUID {
	e.t.Helper()
	var a store.Agent
	code := e.do("POST", "/v1/agents", map[string]any{
		"name": fmt.Sprintf("fake-%d-%d", steps, delayMS),
		"configuration": map[string]any{
			"model": "fake:echo", "fake": map[string]any{"steps": steps, "step_delay_ms": delayMS},
		},
	}, nil, &a)
	if code != 201 && code != 200 {
		e.t.Fatalf("create agent: %d", code)
	}
	return a.ID
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (e *env) run(id uuid.UUID) store.Run {
	e.t.Helper()
	r, err := st.GetRun(context.Background(), e.tenant, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) journal(id uuid.UUID) []events.Event {
	e.t.Helper()
	evs, err := st.ListEvents(context.Background(), e.tenant, id, 0, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	return evs
}

func count(evs []events.Event, typ events.Type) int {
	n := 0
	for _, e := range evs {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// Phase 2 DoD: many workers, many runs; every run executes exactly once.
func TestWorkersExecuteEachRunExactlyOnce(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	agentID := e.fakeAgent(3, 0)

	const total = 200
	ids := make([]uuid.UUID, total)
	for i := range ids {
		r, code := e.createRun(agentID, "")
		if code != 201 {
			t.Fatalf("create run %d: %d", i, code)
		}
		ids[i] = r.ID
	}

	for i := range 4 {
		startWorker(t, fastConfig(fmt.Sprintf("w%d-%s", i, uuid.NewString()[:4]), 5))
	}

	waitFor(t, 60*time.Second, "all runs completed", func() bool {
		var n int
		_ = st.Pool.QueryRow(context.Background(),
			`SELECT COUNT(*) FROM runs WHERE tenant_id = $1 AND status = 'COMPLETED'`, e.tenant).Scan(&n)
		return n == total
	})

	workersUsed := map[string]bool{}
	for _, id := range ids {
		evs := e.journal(id)
		if n := count(evs, events.RunStarted); n != 1 {
			t.Fatalf("run %s started %d times", id, n)
		}
		if n := count(evs, events.StepStarted); n != 3 {
			t.Fatalf("run %s ran %d step attempts, want 3", id, n)
		}
		var p events.RunStartedPayload
		_ = json.Unmarshal(evs[1].Payload, &p)
		workersUsed[p.WorkerID] = true
		r := e.run(id)
		if r.StepsCompleted != 3 || string(r.Output) == "" {
			t.Fatalf("run %s: %+v", id, r)
		}
	}
	if len(workersUsed) < 2 {
		t.Fatalf("work was not distributed: %v", workersUsed)
	}
}

// Worker dies mid-step; another takes over after lease expiry without
// re-running completed steps.
func TestCrashedWorkerRunIsRecovered(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	run, _ := e.createRun(e.fakeAgent(4, 300), "")

	a := startWorker(t, fastConfig("crashy-"+uuid.NewString()[:4], 1))
	// Crash while step 2 is in flight (step 1 already durable).
	waitFor(t, 10*time.Second, "step 2 running", func() bool {
		s, _ := st.ListSteps(context.Background(), e.tenant, run.ID)
		return len(s) == 2 && s[0].Status == domain.StepCompleted && s[1].Status == domain.StepRunning
	})
	a.crash()

	crashed := e.run(run.ID)
	if crashed.Status != domain.RunRunning {
		t.Fatalf("after crash run is %s", crashed.Status)
	}
	doneBefore := crashed.StepsCompleted

	startWorker(t, fastConfig("rescuer-"+uuid.NewString()[:4], 1))
	waitFor(t, 15*time.Second, "run completed by rescuer", func() bool { return e.run(run.ID).Status == domain.RunCompleted })

	evs := e.journal(run.ID)
	if count(evs, events.RunRecovered) != 1 || count(evs, events.RunStarted) != 2 {
		t.Fatalf("recovered=%d started=%d", count(evs, events.RunRecovered), count(evs, events.RunStarted))
	}
	steps, _ := st.ListSteps(context.Background(), e.tenant, run.ID)
	if len(steps) != 4 {
		t.Fatalf("steps = %d", len(steps))
	}
	for _, s := range steps[:doneBefore] {
		if s.Attempt != 1 {
			t.Fatalf("step %s completed before the crash was re-run (attempt %d)", s.Key, s.Attempt)
		}
	}
	if count(evs, events.StepRequeued) != 1 {
		t.Fatalf("expected the interrupted step to be requeued once, got %d", count(evs, events.StepRequeued))
	}
}

// A worker that lost its lease cannot write anything, even if it comes back.
func TestZombieWorkerIsFenced(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	ctx := context.Background()
	run, _ := e.createRun(e.fakeAgent(1, 0), "")
	_, _ = st.Pool.Exec(ctx, `UPDATE runs SET available_at = NOW() WHERE id = $1`, run.ID)

	var zombie *store.Lease
	waitFor(t, 5*time.Second, "claim", func() bool {
		l, err := st.ClaimRun(ctx, "zombie", 50*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if l != nil && l.RunID != run.ID {
			t.Fatalf("claimed unexpected run %s", l.RunID)
		}
		zombie = l
		return l != nil
	})
	time.Sleep(100 * time.Millisecond) // lease expires
	if _, err := st.Reap(ctx, 10); err != nil {
		t.Fatal(err)
	}
	fresh, err := st.ClaimRun(ctx, "fresh", time.Minute)
	if err != nil || fresh == nil || fresh.Token <= zombie.Token {
		t.Fatalf("fresh claim: %+v %v", fresh, err)
	}

	_, err = st.AppendEvents(ctx, e.tenant, run.ID, &zombie.Token, []events.Event{
		events.MustNew(events.RunCompleted, events.RunCompletedPayload{Output: json.RawMessage(`"stale"`)}),
	})
	if !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("zombie append: %v", err)
	}
	if _, err := st.RenewLease(ctx, zombie, time.Minute); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("zombie renew: %v", err)
	}
	if err := st.ReleaseRun(ctx, zombie, "x"); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("zombie release: %v", err)
	}
	if _, err := st.RenewLease(ctx, fresh, time.Minute); err != nil {
		t.Fatalf("fresh owner lost lease: %v", err)
	}
}

// Two claimers never hold the same run at once.
func TestConcurrentClaimsAreExclusive(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	ctx := context.Background()
	agentID := e.fakeAgent(1, 0)
	const total = 50
	for range total {
		e.createRun(agentID, "")
	}
	var (
		mu      sync.Mutex
		claimed = map[uuid.UUID]int{}
		wg      sync.WaitGroup
	)
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				l, err := st.ClaimRun(ctx, fmt.Sprintf("c%d", i), time.Minute)
				if err != nil {
					t.Error(err)
					return
				}
				if l == nil {
					return
				}
				mu.Lock()
				claimed[l.RunID]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(claimed) != total {
		t.Fatalf("claimed %d distinct runs, want %d", len(claimed), total)
	}
	for id, n := range claimed {
		if n != 1 {
			t.Fatalf("run %s claimed %d times", id, n)
		}
	}
}

// Graceful shutdown lets in-flight runs finish.
func TestGracefulShutdownDrains(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	run, _ := e.createRun(e.fakeAgent(3, 200), "")
	w := startWorker(t, fastConfig("graceful-"+uuid.NewString()[:4], 1))
	waitFor(t, 5*time.Second, "run started", func() bool { return e.run(run.ID).Status == domain.RunRunning })
	w.stop()
	if r := e.run(run.ID); r.Status != domain.RunCompleted {
		t.Fatalf("after graceful stop run is %s", r.Status)
	}
}

// When the grace period runs out, the run is released back to the queue
// immediately instead of waiting for lease expiry.
func TestShutdownPastGraceReleasesRun(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	run, _ := e.createRun(e.fakeAgent(2, 3000), "")
	cfg := fastConfig("impatient-"+uuid.NewString()[:4], 1)
	cfg.ShutdownGrace = 100 * time.Millisecond
	cfg.LeaseDuration = time.Minute
	w := startWorker(t, cfg)
	waitFor(t, 5*time.Second, "run started", func() bool { return e.run(run.ID).Status == domain.RunRunning })
	w.stop()

	r := e.run(run.ID)
	evs := e.journal(run.ID)
	if r.Status != domain.RunPending || count(evs, events.RunRecovered) != 1 {
		t.Fatalf("status=%s recovered=%d", r.Status, count(evs, events.RunRecovered))
	}
	var p events.RunRecoveredPayload
	_ = json.Unmarshal(evs[len(evs)-1].Payload, &p)
	if p.Reason != "worker_shutdown" {
		t.Fatalf("reason = %q", p.Reason)
	}
}

// Cancelling a running run interrupts the in-flight step via the heartbeat.
func TestCancelRunningRunViaHeartbeat(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	run, _ := e.createRun(e.fakeAgent(3, 5000), "")
	startWorker(t, fastConfig("cancel-"+uuid.NewString()[:4], 1))
	waitFor(t, 5*time.Second, "step running", func() bool {
		s, _ := st.ListSteps(context.Background(), e.tenant, run.ID)
		return len(s) == 1 && s[0].Status == domain.StepRunning
	})
	start := time.Now()
	e.do("POST", "/v1/runs/"+run.ID.String()+"/cancel", nil, nil, nil)
	waitFor(t, 3*time.Second, "run cancelled", func() bool { return e.run(run.ID).Status == domain.RunCancelled })
	if time.Since(start) > 2*time.Second {
		t.Fatalf("cancellation took %v", time.Since(start))
	}
	steps, _ := st.ListSteps(context.Background(), e.tenant, run.ID)
	if steps[0].Status != domain.StepCancelled {
		t.Fatalf("step = %s", steps[0].Status)
	}
}

func TestStepFailureFailsRun(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	var a store.Agent
	e.do("POST", "/v1/agents", map[string]any{"name": "failing", "configuration": map[string]any{
		"model": "fake:echo", "fake": map[string]any{"steps": 3, "fail_at_step": 2}}}, nil, &a)
	run, _ := e.createRun(a.ID, "")
	startWorker(t, fastConfig("fail-"+uuid.NewString()[:4], 1))
	waitFor(t, 5*time.Second, "run failed", func() bool { return e.run(run.ID).Status == domain.RunFailed })
	r := e.run(run.ID)
	if r.StepsCompleted != 1 || string(r.Error) == "" {
		t.Fatalf("run: %+v", r)
	}
}

func TestMaxStepsSuspendsRun(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	agentID := e.fakeAgent(5, 0)
	var r store.Run
	e.do("POST", "/v1/runs", map[string]any{"agent_id": agentID, "input": map[string]any{},
		"limits": map[string]any{"max_steps": 2}}, nil, &r)
	startWorker(t, fastConfig("limit-"+uuid.NewString()[:4], 1))
	waitFor(t, 5*time.Second, "run suspended", func() bool { return e.run(r.ID).Status == domain.RunSuspended })
	got := e.run(r.ID)
	if got.StepsCompleted != 2 || got.SuspendReason == nil || *got.SuspendReason != "limit_exceeded:max_steps" {
		t.Fatalf("run: %+v", got)
	}
}

func TestWorkersEndpoint(t *testing.T) {
	e := newEnv(t)
	id := "listed-" + uuid.NewString()[:4]
	startWorker(t, fastConfig(id, 2))
	var out struct{ Data []store.WorkerInfo }
	waitFor(t, 3*time.Second, "worker listed", func() bool {
		e.do("GET", "/v1/workers", nil, nil, &out)
		for _, w := range out.Data {
			if w.ID == id && w.Status == "ACTIVE" {
				return true
			}
		}
		return false
	})
}

// A run that goes back to the queue (here released; a tool, an approval or a
// sleep end the same way) is claimed before runs created after it.
func TestRequeuedRunKeepsItsPlace(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	ctx := context.Background()
	agent := e.fakeAgent(1, 0)
	older, _ := e.createRun(agent, "")
	_, _ = st.Pool.Exec(ctx, `UPDATE runs SET available_at = NOW() WHERE id = $1`, older.ID)
	l, err := st.ClaimRun(ctx, "w", time.Minute)
	if err != nil || l == nil || l.RunID != older.ID {
		t.Fatalf("first claim: %+v %v", l, err)
	}
	newer, _ := e.createRun(agent, "")
	_, _ = st.Pool.Exec(ctx, `UPDATE runs SET available_at = NOW() WHERE id = $1`, newer.ID)
	if err := st.ReleaseRun(ctx, l, "test"); err != nil { // older is claimable again, later than newer
		t.Fatal(err)
	}
	next, err := st.ClaimRun(ctx, "w", time.Minute)
	if err != nil || next == nil {
		t.Fatalf("second claim: %+v %v", next, err)
	}
	if next.RunID != older.ID {
		t.Fatalf("claimed the newer run %s before the requeued older run %s", next.RunID, older.ID)
	}
}
