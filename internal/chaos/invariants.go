// Package chaos verifies Sinuelo's guarantees under real process failures.
package chaos

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

type Violation struct {
	RunID uuid.UUID
	Rule  string
	Info  string
}

func (v Violation) String() string { return fmt.Sprintf("run %s: %s: %s", v.RunID, v.Rule, v.Info) }

// Options for Check.
type Options struct {
	// Settled requires every run to have reached a resting state: terminal,
	// SUSPENDED for a known reason, or WAITING on a future timer.
	Settled bool
	// SkipLeases skips lease and fencing rules, for tests that append
	// events directly instead of going through a worker.
	SkipLeases bool
}

var restingSuspend = map[string]bool{"approval_required": true, "reconciliation_required": true}

// Check verifies the database for the given tenant against the invariants
// that must hold no matter which processes died and when.
func Check(ctx context.Context, st *store.Store, tenantID uuid.UUID, opt Options) ([]Violation, error) {
	rows, err := st.Pool.Query(ctx, `SELECT id FROM runs WHERE tenant_id = $1 ORDER BY id`, tenantID)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []Violation
	for _, id := range ids {
		vs, err := checkRun(ctx, st, tenantID, id, opt)
		if err != nil {
			return nil, fmt.Errorf("run %s: %w", id, err)
		}
		out = append(out, vs...)
	}
	return out, nil
}

func checkRun(ctx context.Context, st *store.Store, tenantID, id uuid.UUID, opt Options) ([]Violation, error) {
	var out []Violation
	bad := func(rule, f string, a ...any) { out = append(out, Violation{id, rule, fmt.Sprintf(f, a...)}) }

	evs, err := st.ListEvents(ctx, tenantID, id, 0, 1_000_000)
	if err != nil {
		return nil, err
	}
	// 1. Journal is gapless and starts at 1.
	for i, e := range evs {
		if e.Sequence != int64(i+1) {
			bad("journal_gap", "event %d has sequence %d", i+1, e.Sequence)
			break
		}
	}
	// 2. Journal replays without error (every transition was legal).
	state, err := events.Reduce(id, evs)
	if err != nil {
		bad("journal_invalid", "%v", err)
		return out, nil
	}
	// Order within the journal: the model is called again only after every
	// call of its previous reply ended, and no call runs without the approval
	// it asked for.
	if err := checkOrder(id, evs, bad); err != nil {
		return nil, err
	}
	// Nothing is left parked that could move on: whoever records the last
	// thing a run waits for resumes it, in the same transaction.
	if (state.Status == domain.RunWaiting || state.Status == domain.RunSuspended) && openCalls(state) && !state.ParkedByWorker() && state.Resting() == nil {
		bad("missed_resume", "%s (%s) with something to do", state.Status, state.SuspendReason)
	}
	// 3. Each step completes at most once; side effects are journaled once.
	completed := map[string]int{}
	for _, e := range evs {
		if e.Type == events.StepCompleted {
			p, _ := events.Decode[events.StepCompletedPayload](e)
			completed[p.StepKey]++
		}
	}
	for k, n := range completed {
		if n > 1 {
			bad("step_completed_twice", "%s completed %d times", k, n)
		}
	}

	// 4. Projections equal the replayed journal.
	run, err := st.GetRun(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if run.Status != state.Status {
		bad("projection_status", "runs.status=%s journal=%s", run.Status, state.Status)
	}
	if run.LastSequence != state.LastSequence {
		bad("projection_sequence", "runs.last_event_sequence=%d journal=%d", run.LastSequence, state.LastSequence)
	}
	if run.StepsCompleted != state.StepsCompleted() || run.StepsTotal != len(state.Steps) {
		bad("projection_steps", "runs=%d/%d journal=%d/%d", run.StepsCompleted, run.StepsTotal, state.StepsCompleted(), len(state.Steps))
	}
	if math.Abs(run.CostUSD-state.CostUSD) > 1e-6 {
		bad("projection_cost", "runs.cost=%f journal=%f", run.CostUSD, state.CostUSD)
	}
	steps, err := st.ListSteps(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if len(steps) != len(state.Steps) {
		bad("projection_steps_rows", "steps table has %d rows, journal %d", len(steps), len(state.Steps))
	}
	for _, s := range steps {
		js, ok := state.Step(s.Key)
		if !ok {
			bad("projection_step_unknown", "%s not in journal", s.Key)
			continue
		}
		if js.Status != s.Status || js.Attempt != s.Attempt {
			bad("projection_step", "%s table=%s/%d journal=%s/%d", s.Key, s.Status, s.Attempt, js.Status, js.Attempt)
		}
	}

	// 5. Leases: only RUNNING runs hold one; fencing tokens never go backwards
	// (RUN_STARTED carries no token, so check the row against its own history:
	// every claim and recovery bumps it, so it is at least the number of claims).
	var owner *string
	var token int64
	if err := st.Pool.QueryRow(ctx, `SELECT lease_owner, fencing_token FROM runs WHERE id = $1`, id).Scan(&owner, &token); err != nil {
		return nil, err
	}
	if opt.SkipLeases {
		// nothing
	} else if (owner != nil) != (run.Status == domain.RunRunning) {
		bad("lease_mismatch", "status=%s lease_owner=%v", run.Status, owner != nil)
	}
	claims := 0
	for _, e := range evs {
		if e.Type == events.RunStarted {
			claims++
		}
	}
	if !opt.SkipLeases && token < int64(claims) {
		bad("fencing_token", "token %d < %d claims", token, claims)
	}

	// 6. Tasks: open tasks only for live runs waiting on them; one open task per step.
	trows, err := st.Pool.Query(ctx, `SELECT step_key, status FROM tasks WHERE run_id = $1`, id)
	if err != nil {
		return nil, err
	}
	open := map[string]int{}
	for trows.Next() {
		var key, status string
		if err := trows.Scan(&key, &status); err != nil {
			return nil, err
		}
		if status == "PENDING" || status == "RUNNING" {
			open[key]++
		}
	}
	if err := trows.Err(); err != nil {
		return nil, err
	}
	for key, n := range open {
		if n > 1 {
			bad("task_duplicate", "%d open tasks for %s", n, key)
		}
		if state.Status.Terminal() {
			bad("task_orphan", "open task %s on %s run", key, state.Status)
		}
		if js, ok := state.Step(key); ok && js.Status.Terminal() {
			bad("task_orphan", "open task for finished step %s (%s)", key, js.Status)
		}
	}

	// 7. Settled: nothing is stuck.
	if opt.Settled {
		switch state.Status {
		case domain.RunCompleted, domain.RunFailed, domain.RunCancelled:
		case domain.RunSuspended:
			if !restingSuspend[state.SuspendReason] && !strings.HasPrefix(state.SuspendReason, "limit_exceeded") {
				bad("stuck", "suspended with reason %q", state.SuspendReason)
			}
		case domain.RunWaiting:
			// Due timers are resumed by the reaper within seconds.
			overdue := state.WaitUntil != nil && time.Since(*state.WaitUntil) > 30*time.Second
			if overdue || (state.WaitUntil == nil && len(open) == 0) {
				bad("stuck", "WAITING with an overdue timer or no open task")
			}
		default:
			bad("stuck", "still %s", state.Status)
		}
	}
	return out, nil
}

func openCalls(s *events.RunState) bool {
	for _, st := range s.Batch() {
		if !st.Status.Terminal() {
			return true
		}
	}
	return false
}

// checkOrder replays the journal, looking at the state before each event.
func checkOrder(id uuid.UUID, evs []events.Event, bad func(rule, f string, a ...any)) error {
	state := events.NewRunState(id)
	var models []string // the model steps scheduled, in order
	for _, e := range evs {
		switch e.Type {
		case events.StepScheduled, events.StepStarted, events.StepDispatched:
			ref, err := events.Decode[events.StepRefPayload](e)
			if err != nil {
				return err
			}
			st, known := state.Step(ref.StepKey)
			isModel := known && st.Type == domain.StepLLMCall
			n := len(models)
			if e.Type == events.StepScheduled {
				p, err := events.Decode[events.StepScheduledPayload](e)
				if err != nil {
					return err
				}
				if p.StepType == domain.StepLLMCall {
					isModel, n = true, len(models)+1
					models = append(models, p.StepKey)
				}
			}
			if isModel && n > 1 {
				if err := resolved(state, models[n-2], n-1, bad); err != nil {
					return err
				}
			}
			if !isModel && known && st.Approval != nil && st.Approval.Status != events.ApprovalApproved {
				bad("ran_without_approval", "%s for %s with approval %s", e.Type, st.Key, st.Approval.Status)
			}
		}
		if err := state.Apply(e); err != nil {
			return err
		}
	}
	return nil
}

// resolved checks that every call of the n-th model reply has a step that ended.
func resolved(state *events.RunState, key string, n int, bad func(rule, f string, a ...any)) error {
	model, ok := state.Step(key)
	if !ok || model.Status != domain.StepCompleted {
		return nil // a model call that failed asked for nothing
	}
	var reply struct {
		ToolCalls []struct {
			ID string `json:"id"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(model.Output, &reply); err != nil {
		return nil // not a model that calls tools
	}
	for _, c := range reply.ToolCalls {
		call := fmt.Sprintf("tool:%d:%s", n, c.ID)
		if st, ok := state.Step(call); !ok {
			bad("model_before_tools", "model call %d with %s never scheduled", n+1, call)
		} else if !st.Status.Terminal() {
			bad("model_before_tools", "model call %d with %s %s", n+1, call, st.Status)
		}
	}
	return nil
}
