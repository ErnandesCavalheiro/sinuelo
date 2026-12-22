package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/retry"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// stateChecks compares the state of every committed append, in the whole
// suite, with a replay of the journal up to the same event: however it was
// built (held by a worker, kept by the store, replayed), it must be the same.
type stateChecks struct {
	mu     sync.Mutex
	failed []string
}

var checks stateChecks

func (c *stateChecks) observe(s *store.Store) store.Observer {
	return func(a store.Appended) {
		journal, err := s.ListEvents(context.Background(), a.TenantID, a.State.RunID, 0, 0)
		if err != nil {
			return // the test is closing
		}
		n := min(int(a.State.LastSequence), len(journal))
		full, err := events.Reduce(a.State.RunID, journal[:n])
		var msg string
		switch {
		case err != nil:
			msg = fmt.Sprintf("run %s: %v", a.State.RunID, err)
		case exported(a.State) != exported(full):
			msg = fmt.Sprintf("run %s at %d: state differs from the journal\n got %s\nwant %s",
				a.State.RunID, a.State.LastSequence, exported(a.State), exported(full))
		default:
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.failed = append(c.failed, msg)
	}
}

// replica is another server or worker process: a store with states of its own.
func replica(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	s.Observer = checks.observe(s)
	t.Cleanup(s.Close)
	return s
}

// Calls in parallel, retries, unknown outcomes, approvals, lost workers and
// cancellation, with every write going through a process picked at random: one
// that wrote last, one that is behind, one that never saw the run, and one
// that keeps nothing.
func TestKeptStatesAcrossProcesses(t *testing.T) {
	ctx := context.Background()
	t.Setenv("SINUELO_STATE_CACHE_MB", "0")
	none := replica(t)
	t.Setenv("SINUELO_STATE_CACHE_MB", "")
	stores := []*store.Store{replica(t), replica(t), replica(t), none}
	e := newEnv(t)
	var r *rand.Rand
	any := func() *store.Store { return stores[r.IntN(len(stores))] }
	started := events.MustNew(events.RunStarted, events.RunStartedPayload{WorkerID: "w"})
	for seed := range uint64(4) {
		r = rand.New(rand.NewPCG(seed, 7))
		l := newLeased(t, e)
		agentName := e.run(l.run).AgentName
		append_ := func(evs ...events.Event) {
			t.Helper()
			// Sometimes from the state the worker holds, sometimes without.
			var known *events.RunState
			if r.IntN(2) == 0 {
				known = l.state
			}
			next, err := any().AppendEventsFrom(ctx, e.tenant, l.run, &l.token, known, evs)
			if err != nil {
				t.Fatalf("append %s: %v", evs[0].Type, err)
			}
			l.state = next
			l.check()
		}
		current := func() *events.RunState {
			t.Helper()
			s, err := st.RebuildState(ctx, e.tenant, l.run)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		append_(started)
		for round := range 8 {
			// A reply with several calls for tool workers.
			var keys []string
			var evs, start, dispatch []events.Event
			var tasks []store.NewTask
			for i := range 1 + r.IntN(3) {
				key := fmt.Sprintf("r%d_%d", round, i)
				ref := events.StepRefPayload{StepKey: key}
				keys = append(keys, key)
				evs = append(evs, l.schedule(key, domain.StepToolCall))
				start = append(start, events.MustNew(events.StepStarted, ref))
				dispatch = append(dispatch, events.MustNew(events.StepDispatched, events.StepDispatchedPayload{StepKey: key}))
				tasks = append(tasks, store.NewTask{StepKey: key, Queue: "kept", Tool: key, Input: json.RawMessage(`{}`),
					IdempotencyKey: l.run.String() + key, Retry: retry.Policy{MaxAttempts: 3, InitialInterval: time.Millisecond}})
			}
			append_(evs...)
			// One call waits for a person first.
			if r.IntN(3) == 0 {
				approval := uuid.Must(uuid.NewV7())
				append_(events.MustNew(events.ApprovalRequested, events.ApprovalRequestedPayload{ApprovalID: approval, StepKey: keys[0], Tool: "t"}),
					events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "approval_required"}))
				if err := any().DecideApproval(ctx, e.tenant, l.run, approval, true, "go", "me"); err != nil {
					t.Fatal(err)
				}
				append_(started)
			}
			append_(start...)
			next, err := any().AppendWithTasks(ctx, e.tenant, l.run, &l.token, l.state,
				append(dispatch, events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: "tools"})), tasks, nil)
			if err != nil {
				t.Fatal(err)
			}
			l.state = next

			open := slices.Clone(keys)
			for len(open) > 0 {
				key := open[r.IntN(len(open))]
				done := func() { open = slices.DeleteFunc(open, func(k string) bool { return k == key }) }
				task, err := any().ClaimTask(ctx, e.tenant, "tw", []string{"kept"},
					[]store.AgentTool{{Agent: agentName, Tool: key}}, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				if task == nil { // a retry that is not due yet
					time.Sleep(2 * time.Millisecond)
					continue
				}
				info := events.ErrorInfo{Code: "c", Message: "m"}
				switch r.IntN(6) {
				case 0:
					err = any().FailTask(ctx, e.tenant, task.ID, task.FencingToken, store.TaskNotProcessed, info, 0)
					if step, _ := current().Step(key); step.Status.Terminal() {
						done()
					}
				case 1: // unknown: a person reconciles it
					err = any().FailTask(ctx, e.tenant, task.ID, task.FencingToken, store.TaskAmbiguous, info, 0)
					if err == nil {
						_, err = any().Reconcile(ctx, e.tenant, l.run, key, store.ReconcileCompleted, json.RawMessage(`1`), "")
					}
					done()
				case 2:
					err = any().FailTask(ctx, e.tenant, task.ID, task.FencingToken, store.TaskPermanent, info, 0)
					done()
				default:
					err = any().CompleteTask(ctx, e.tenant, task.ID, task.FencingToken, json.RawMessage(`{"b":1,"a":"é"}`))
					done()
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			// The calls ended: exactly one of them queued the run.
			if s := current(); s.Status != domain.RunPending {
				t.Fatalf("seed %d round %d: run is %s (%s)", seed, round, s.Status, s.SuspendReason)
			}
			append_(started)
			if r.IntN(4) == 0 { // the worker gives the run up
				lease := &store.Lease{RunID: l.run, TenantID: e.tenant, WorkerID: "w"}
				if err := st.Pool.QueryRow(ctx, `UPDATE runs SET lease_owner = 'w' WHERE id = $1 RETURNING fencing_token`,
					l.run).Scan(&lease.Token); err != nil {
					t.Fatal(err)
				}
				if err := any().ReleaseRun(ctx, lease, "test"); err != nil {
					t.Fatal(err)
				}
				l.token = lease.Token + 1
				append_(started)
			}
		}
		if _, err := any().RequestCancel(ctx, e.tenant, l.run, "x"); err != nil {
			t.Fatal(err)
		}
		append_(events.MustNew(events.RunCancelled, events.ReasonPayload{}))
	}
}

// rewrite changes a journal behind the runtime's back, which the trigger that
// keeps it append-only has to be switched off for.
func rewrite(t *testing.T, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, step := range []func() error{
		func() error { _, err := tx.Exec(ctx, `ALTER TABLE run_events DISABLE TRIGGER USER`); return err },
		func() error { _, err := tx.Exec(ctx, sql, args...); return err },
		func() error { _, err := tx.Exec(ctx, `ALTER TABLE run_events ENABLE TRIGGER USER`); return err },
		func() error { return tx.Commit(ctx) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
}

// A kept state is used instead of reading the journal again, and only while
// the journal still has the events it was built from.
func TestKeptStateReadsOnlyNewEvents(t *testing.T) {
	ctx := context.Background()
	warm, cold := replica(t), replica(t)
	e := newEnv(t)
	e.noWorker = true
	run, _ := e.createRun(e.createAgent("kept-"+uuid.NewString()).ID, "")
	l := &leased{t: t, e: e, run: run.ID}
	append_ := func(s *store.Store, evs ...events.Event) (*events.RunState, error) {
		return s.AppendEvents(ctx, e.tenant, l.run, nil, evs)
	}
	key := "a"
	approval := uuid.Must(uuid.NewV7())
	if _, err := append_(warm,
		events.MustNew(events.RunStarted, events.RunStartedPayload{}),
		l.schedule(key, domain.StepToolCall),
		events.MustNew(events.ApprovalRequested, events.ApprovalRequestedPayload{ApprovalID: approval, StepKey: key, Tool: "t"}),
		events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "approval_required"}),
	); err != nil {
		t.Fatal(err)
	}

	// The tail is lost, as after a failover to a replica that was behind, and
	// other events take the same sequences.
	rewrite(t, `DELETE FROM run_events WHERE run_id = $1 AND sequence > 3`, l.run)
	if _, err := st.Pool.Exec(ctx, `UPDATE runs SET last_event_sequence = 3, status = 'RUNNING' WHERE id = $1`, l.run); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `DELETE FROM approvals WHERE run_id = $1`, l.run); err != nil {
		t.Fatal(err)
	}
	if _, err := append_(cold, events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: key}),
		events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: key, Output: json.RawMessage(`1`)}),
		l.schedule("b", domain.StepToolCall),
		events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "approval_required"})); err != nil {
		t.Fatal(err)
	}
	// warm checks this state against the journal when it commits.
	state, err := append_(warm, events.MustNew(events.RunResumed, events.ReasonPayload{}))
	if err != nil {
		t.Fatal(err)
	}
	if step, _ := state.Step(key); step.Status != domain.StepCompleted || step.Approval != nil {
		t.Fatalf("kept state outlived its events: %s %v", step.Status, step.Approval)
	}

	// With the start of the journal unreadable, only a kept state gets on.
	original := scheduled(t, l, key)
	rewrite(t, `UPDATE run_events SET payload = '[]' WHERE run_id = $1 AND sequence = 3`, l.run)
	defer rewrite(t, `UPDATE run_events SET payload = $2 WHERE run_id = $1 AND sequence = 3`, l.run, original)
	warm.Observer = nil // it replays too
	if _, err := append_(warm, events.MustNew(events.RunStarted, events.RunStartedPayload{})); err != nil {
		t.Fatalf("append with a kept state: %v", err)
	}
	if _, err := st.RebuildState(ctx, e.tenant, l.run); err == nil {
		t.Fatal("the journal should not replay")
	}
}

// scheduled is the payload of the step's STEP_SCHEDULED, to put it back.
func scheduled(t *testing.T, l *leased, key string) json.RawMessage {
	t.Helper()
	full, err := st.RebuildState(context.Background(), l.e.tenant, l.run)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := full.Step(key)
	return events.MustNew(events.StepScheduled, events.StepScheduledPayload{StepKey: key, StepID: s.ID,
		StepType: s.Type, Name: s.Name, Input: s.Input, IdempotencyKey: s.IdempotencyKey}).Payload
}
