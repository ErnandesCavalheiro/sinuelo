package integration

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/agent"
	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/engine"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/retry"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
	"github.com/ErnandesCavalheiro/sinuelo/internal/worker"
)

// breakableAgent makes the engine return an unexpected error (an action it
// does not know) until it is fixed.
type breakableAgent struct{ fixed *atomic.Bool }

func (a breakableAgent) Next(*events.RunState) (agent.Action, error) {
	if a.fixed.Load() {
		return agent.Action{Kind: agent.ActionComplete, Output: json.RawMessage(`{"text":"ok"}`)}, nil
	}
	return agent.Action{Kind: 99}, nil
}

func (breakableAgent) RunStep(context.Context, *events.RunState, *events.StepState) (json.RawMessage, *events.Usage, error) {
	return nil, nil, errors.New("not used")
}

func (breakableAgent) Policy(*events.StepState) agent.StepPolicy { return agent.StepPolicy{} }

func startBreakableWorker(t *testing.T, cfg worker.Config, fixed *atomic.Bool) {
	t.Helper()
	reg := agent.NewRegistry()
	reg["breakable"] = func(json.RawMessage) (agent.Agent, error) { return breakableAgent{fixed}, nil }
	w := worker.New(cfg, st, &engine.Engine{Store: st, Agents: reg, Logger: quiet}, quiet)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := w.Run(ctx); err != nil {
			t.Errorf("worker: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func (e *env) breakableRun() store.Run {
	e.t.Helper()
	a, _, err := st.CreateAgent(context.Background(), e.tenant, "breakable", json.RawMessage(`{"model":"breakable:x"}`))
	if err != nil {
		e.t.Fatal(err)
	}
	r, code := e.createRun(a.ID, "")
	if code != 201 {
		e.t.Fatalf("create run: %d", code)
	}
	return r
}

// A run whose execution always fails backs off instead of being claimed again
// at once, so a newer run of another tenant is not held back, even on the only
// slot there is. After the limit it is suspended, and a person can resume it.
func TestFailingRunBacksOffAndIsSuspended(t *testing.T) {
	drainQueue(t)
	bad, good := newEnv(t), newEnv(t)
	failing := bad.breakableRun()
	healthy, _ := good.createRun(good.fakeAgent(2, 0), "")

	cfg := fastConfig("errors-"+uuid.NewString()[:4], 1)
	cfg.ErrorRetry = retry.Policy{MaxAttempts: 4, InitialInterval: 200 * time.Millisecond, MaxInterval: 400 * time.Millisecond, Multiplier: 2}
	var fixed atomic.Bool
	startBreakableWorker(t, cfg, &fixed)

	waitFor(t, 5*time.Second, "healthy run completed", func() bool { return good.run(healthy.ID).Status == domain.RunCompleted })
	waitFor(t, 10*time.Second, "failing run suspended", func() bool { return bad.run(failing.ID).Status == domain.RunSuspended })

	evs := bad.journal(failing.ID)
	if done := good.run(healthy.ID).CompletedAt; !done.Before(evs[len(evs)-1].CreatedAt) {
		t.Error("the healthy run waited for the failing one to be given up")
	}
	var waits []time.Duration
	for _, e := range evs {
		if e.Type == events.RunWaiting {
			p, _ := events.Decode[events.ReasonPayload](e)
			waits = append(waits, p.Until.Sub(e.CreatedAt).Round(50*time.Millisecond))
		}
	}
	if len(waits) != 3 || waits[0] != 200*time.Millisecond || waits[1] != 400*time.Millisecond || waits[2] != 400*time.Millisecond {
		t.Errorf("waits = %v, want 200ms, 400ms and 400ms (capped)", waits)
	}
	if n := count(evs, events.RunStarted); n != 4 {
		t.Errorf("executed %d times, want 4", n)
	}
	last, _ := events.Decode[events.ReasonPayload](evs[len(evs)-1])
	if r := bad.run(failing.ID); r.SuspendReason == nil || *r.SuspendReason != events.WorkerError ||
		last.Error == nil || last.Error.Message != "agent returned unknown action 99" {
		t.Errorf("reason %v, error %+v", r.SuspendReason, last.Error)
	}

	time.Sleep(time.Second) // longer than any backoff here, plus the reaper's interval
	if n := len(bad.journal(failing.ID)); n != len(evs) {
		t.Errorf("%d more events after the run was suspended", n-len(evs))
	}

	fixed.Store(true)
	if code := bad.do("POST", "/v1/runs/"+failing.ID.String()+"/resume", nil, nil, nil); code != 200 {
		t.Fatalf("resume: %d", code)
	}
	waitFor(t, 5*time.Second, "resumed run completed", func() bool { return bad.run(failing.ID).Status == domain.RunCompleted })
}

// Parking a run is fenced like any other write of a worker, and a cancel
// request that the failed worker did not get to is honored.
func TestParkFailedRunIsFencedAndHonorsCancel(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	ctx := context.Background()
	run, _ := e.createRun(e.fakeAgent(1, 0), "")
	claim := func() *store.Lease {
		t.Helper()
		l, err := st.ClaimRun(ctx, "w", time.Minute)
		if err != nil || l == nil || l.RunID != run.ID {
			t.Fatalf("claim: %+v %v", l, err)
		}
		return l
	}
	stale := claim()
	if err := st.ReleaseRun(ctx, stale, "worker_shutdown"); err != nil {
		t.Fatal(err)
	}
	current := claim() // a graceful release is claimable at once
	if err := st.ParkFailedRun(ctx, stale, errors.New("late"), retry.Default()); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("stale lease: %v", err)
	}
	if s := e.run(run.ID).Status; s != domain.RunRunning {
		t.Fatalf("status = %s", s)
	}
	if code := e.do("POST", "/v1/runs/"+run.ID.String()+"/cancel", nil, nil, nil); code >= 300 {
		t.Fatalf("cancel: %d", code)
	}
	if err := st.ParkFailedRun(ctx, current, errors.New("boom"), retry.Default()); err != nil {
		t.Fatal(err)
	}
	if s := e.run(run.ID).Status; s != domain.RunCancelled {
		t.Fatalf("status = %s", s)
	}
}

// Runs whose journal cannot be replayed fail in the claim or in the reaper,
// before any worker owns them. They must not hold back the others there.
func TestUnreadableJournalDoesNotBlockOthers(t *testing.T) {
	drainQueue(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	e := newEnv(t)
	agentID := e.fakeAgent(1, 0)

	// A tenant without the invariant check: its journals are broken on purpose.
	broken, err := st.CreateTenant(ctx, t.Name()+"-broken")
	if err != nil {
		t.Fatal(err)
	}
	ba, _, err := st.CreateAgent(ctx, broken.ID, "a", json.RawMessage(`{"model":"fake:echo"}`))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exec(`UPDATE runs SET status = 'CANCELLED' WHERE tenant_id = $1`, broken.ID) })
	create := func() uuid.UUID {
		t.Helper()
		r, _, err := st.CreateRun(ctx, broken.ID, store.CreateRunParams{AgentID: ba.ID, Input: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	corrupt := func(id uuid.UUID) {
		t.Helper()
		exec(`INSERT INTO run_events (tenant_id, run_id, sequence, event_type, payload)
			SELECT tenant_id, id, last_event_sequence + 1, 'NO_SUCH_EVENT', '{}' FROM runs WHERE id = $1`, id)
		exec(`UPDATE runs SET last_event_sequence = last_event_sequence + 1 WHERE id = $1`, id)
	}
	lease := func(want uuid.UUID) {
		t.Helper()
		if l, err := st.ClaimRun(ctx, "gone", time.Millisecond); err != nil || l == nil || l.RunID != want {
			t.Fatalf("claim: %+v %v", l, err)
		}
	}

	expired := create()
	lease(expired)
	corrupt(expired)
	healthyExpired, _ := e.createRun(agentID, "") // its lease expires after the broken one's
	lease(healthyExpired.ID)
	queued := create()
	corrupt(queued)
	healthyQueued, _ := e.createRun(agentID, "")

	startWorker(t, fastConfig("unreadable-"+uuid.NewString()[:4], 1))
	for _, id := range []uuid.UUID{healthyExpired.ID, healthyQueued.ID} {
		waitFor(t, 5*time.Second, "healthy run completed", func() bool { return e.run(id).Status == domain.RunCompleted })
	}
	var aside int
	if err := st.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id = $1
		AND ((status = 'PENDING' AND available_at > NOW() + INTERVAL '30 seconds')
		  OR (status = 'RUNNING' AND lease_expires_at > NOW() + INTERVAL '30 seconds'))`, broken.ID).Scan(&aside); err != nil {
		t.Fatal(err)
	}
	if aside != 2 {
		t.Errorf("%d broken runs put aside, want 2", aside)
	}
}
