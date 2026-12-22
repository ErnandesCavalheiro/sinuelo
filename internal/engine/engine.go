// Package engine executes one leased run: it recovers interrupted steps, asks
// the agent for the next action and journals every transition with the
// worker's fencing token.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/agent"
	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// ErrCancelRequested is the cancellation cause a worker uses when the user
// asked to cancel the run; the engine then journals RUN_CANCELLED.
var ErrCancelRequested = errors.New("run cancellation requested")

type Engine struct {
	Store  *store.Store
	Agents agent.Registry
	Logger *slog.Logger
}

type execution struct {
	e     *Engine
	lease *store.Lease
	log   *slog.Logger
	// state is the run as of this worker's last committed append. It only
	// moves forward on success, and each append starts from it.
	state *events.RunState
}

// Execute drives the run until it completes, fails, suspends or ctx ends.
// It returns nil when the run reached a resting state it journaled itself.
// When ctx is cancelled it returns context.Cause(ctx).
func (e *Engine) Execute(ctx context.Context, lease *store.Lease) error {
	x := &execution{e: e, lease: lease, log: e.Logger.With(
		"run_id", lease.RunID, "tenant_id", lease.TenantID, "worker_id", lease.WorkerID, "fencing_token", lease.Token)}

	snapshot, err := e.Store.AgentSnapshot(ctx, lease.TenantID, lease.RunID)
	if err != nil {
		return x.interrupted(ctx, err)
	}
	state := lease.State
	if state == nil {
		if state, err = e.Store.RebuildState(ctx, lease.TenantID, lease.RunID); err != nil {
			return x.interrupted(ctx, err)
		}
	}
	x.state = state
	ag, err := e.Agents.Build(snapshot)
	if err != nil {
		_, aerr := x.append(ctx, events.MustNew(events.RunFailed, events.RunFailedPayload{
			Error: events.ErrorInfo{Code: "agent_config", Message: err.Error()}}))
		return aerr
	}

	if state, err = x.recoverInterrupted(ctx, ag, state); err != nil || x.state.Status != domain.RunRunning {
		return err
	}

	for {
		if ctx.Err() != nil {
			return x.interrupted(ctx, ctx.Err())
		}
		if state.CancelRequested {
			_, err := x.append(context.WithoutCancel(ctx), events.MustNew(events.RunCancelled, events.ReasonPayload{Reason: "user_requested"}))
			return err
		}

		step := firstReady(state)
		if step == nil {
			action, err := ag.Next(state)
			if err != nil {
				_, aerr := x.append(ctx, events.MustNew(events.RunFailed, events.RunFailedPayload{
					Error: events.ErrorInfo{Code: "agent_error", Message: err.Error()}}))
				return aerr
			}
			switch action.Kind {
			case agent.ActionComplete:
				_, err := x.append(ctx, events.MustNew(events.RunCompleted, events.RunCompletedPayload{Output: action.Output}))
				if err == nil {
					x.log.Debug("run completed", "steps", len(state.Steps), "cost_usd", state.CostUSD)
				}
				return err
			case agent.ActionAwaitMessage:
				_, err := x.append(ctx,
					events.MustNew(events.AgentReplied, *action.Reply),
					events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: events.WaitingForMessage}))
				return err
			case agent.ActionFail:
				_, err := x.append(ctx, events.MustNew(events.RunFailed, events.RunFailedPayload{Error: *action.Error}))
				return err
			case agent.ActionStep:
				if reason := limitExceeded(state); reason != "" {
					_, err := x.append(ctx, events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: reason}))
					return err
				}
				state, err = x.append(ctx, events.MustNew(events.StepScheduled, events.StepScheduledPayload{
					StepKey: action.Step.Key, StepID: uuid.Must(uuid.NewV7()), StepType: action.Step.Type,
					Name: action.Step.Name, Input: action.Step.Input,
					IdempotencyKey: lease.RunID.String() + ":" + action.Step.Key,
				}))
				if err != nil {
					return x.interrupted(ctx, err)
				}
				step, _ = state.Step(action.Step.Key)
			default:
				return fmt.Errorf("agent returned unknown action %d", action.Kind)
			}
		}

		if pol := ag.Policy(step); pol.RequiresApproval {
			var proceed bool
			if state, proceed, err = x.checkApproval(ctx, state, step.Key); err != nil || !proceed {
				return err
			}
			if x.state.Status != domain.RunRunning {
				return nil
			}
			if st, _ := state.Step(step.Key); st.Status != domain.StepReady {
				continue // rejected: the agent sees the failed step
			}
		}

		if state, err = x.runStep(ctx, ag, state, step.Key); err != nil || x.state.Status != domain.RunRunning {
			return err
		}
	}
}

// checkApproval gates a step on a human decision. proceed=false means the run
// was suspended to wait for one.
func (x *execution) checkApproval(ctx context.Context, state *events.RunState, key string) (*events.RunState, bool, error) {
	step, _ := state.Step(key)
	ap := step.Approval
	switch {
	case ap == nil:
		var in struct {
			Tool  string          `json:"tool"`
			Input json.RawMessage `json:"input"`
		}
		_ = json.Unmarshal(step.Input, &in)
		if in.Tool == "" {
			in.Tool = step.Name
		}
		st, err := x.append(ctx,
			events.MustNew(events.ApprovalRequested, events.ApprovalRequestedPayload{
				ApprovalID: uuid.Must(uuid.NewV7()), StepKey: key, Tool: in.Tool, Input: in.Input}),
			events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "approval_required"}))
		if err != nil {
			return state, false, x.interrupted(ctx, err)
		}
		x.log.Debug("approval requested", "step_key", key)
		return st, false, nil
	case ap.Status == events.ApprovalApproved:
		return state, true, nil
	case ap.Status == events.ApprovalRejected:
		msg := "a human rejected this action"
		if ap.Comment != "" {
			msg += ": " + ap.Comment
		}
		st, err := x.append(ctx, events.MustNew(events.StepFailed, events.StepFailedPayload{StepKey: key,
			Error: events.ErrorInfo{Code: "approval_rejected", Message: msg}}))
		if err != nil {
			return state, false, x.interrupted(ctx, err)
		}
		return st, true, nil
	default:
		return state, false, fmt.Errorf("step %s approval is %s", key, ap.Status)
	}
}

func (x *execution) runStep(ctx context.Context, ag agent.Agent, _ *events.RunState, key string) (*events.RunState, error) {
	state, err := x.append(ctx, events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: key}))
	if err != nil {
		return state, x.interrupted(ctx, err)
	}
	step, _ := state.Step(key)
	log := x.log.With("step_key", key, "step_type", step.Type, "attempt", step.Attempt)
	start := time.Now()

	out, usage, err := ag.RunStep(ctx, state, step)
	if err != nil {
		if ctx.Err() != nil {
			// The step was cut short (lease lost, cancel, shutdown). Its outcome
			// is unknown to the journal; recovery decides on the next claim.
			return state, x.interrupted(ctx, err)
		}
		var sl *agent.Sleep
		if errors.As(err, &sl) {
			now, err := x.e.Store.Now(ctx)
			if err != nil {
				return state, x.interrupted(ctx, err)
			}
			until := now.Add(sl.For)
			out, _ := json.Marshal(map[string]any{"slept_until": until})
			st, err := x.append(ctx,
				events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: step.Key, Output: out}),
				events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: "sleep:" + step.Key, Until: &until}))
			if err != nil {
				return state, x.interrupted(ctx, err)
			}
			return st, nil
		}
		var d *agent.Deferred
		if errors.As(err, &d) {
			return x.dispatch(ctx, ag, state, step, d)
		}
		return x.stepFailed(ctx, ag, state, step, err)
	}
	if usage != nil && usage.LatencyMS == 0 {
		usage.LatencyMS = time.Since(start).Milliseconds()
	}
	state, err = x.append(ctx, events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: key, Output: out, Usage: usage}))
	if err != nil {
		return state, x.interrupted(ctx, err)
	}
	log.Debug("step completed", "duration_ms", time.Since(start).Milliseconds())
	return state, nil
}

// recoverInterrupted applies D5 to steps a previous owner left RUNNING:
// idempotent steps are requeued; the others are marked UNKNOWN and the run is
// suspended for reconciliation. Steps waiting on a retry are requeued.
func (x *execution) recoverInterrupted(ctx context.Context, ag agent.Agent, state *events.RunState) (*events.RunState, error) {
	var evs []events.Event
	suspend := false
	for _, st := range state.Steps {
		if st.Status == domain.StepRetrying {
			// The retry timer that woke this run is due.
			evs = append(evs, events.MustNew(events.StepRequeued, events.StepRefPayload{StepKey: st.Key, Reason: "retry_due"}))
			continue
		}
		if st.Status != domain.StepRunning {
			continue
		}
		if !ag.Policy(st).Idempotent {
			evs = append(evs, events.MustNew(events.StepUnknown, events.StepRefPayload{StepKey: st.Key, Reason: "interrupted_non_idempotent"}))
			suspend = true
			continue
		}
		evs = append(evs, events.MustNew(events.StepRequeued, events.StepRefPayload{StepKey: st.Key, Reason: "interrupted"}))
	}
	if suspend {
		evs = append(evs, events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "reconciliation_required"}))
	}
	if len(evs) == 0 {
		return state, nil
	}
	x.log.Debug("recovering interrupted steps", "events", len(evs), "suspend", suspend)
	st, err := x.append(ctx, evs...)
	if err != nil {
		return state, x.interrupted(ctx, err)
	}
	return st, nil
}

// dispatch hands a step to tool workers and parks the run until they report.
func (x *execution) dispatch(ctx context.Context, ag agent.Agent, state *events.RunState, step *events.StepState, d *agent.Deferred) (*events.RunState, error) {
	pol := ag.Policy(step)
	input := d.Input
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	st, err := x.e.Store.AppendWithTask(ctx, x.lease.TenantID, x.lease.RunID, &x.lease.Token, x.state,
		[]events.Event{events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: "tool:" + step.Key})},
		store.NewTask{StepKey: step.Key, Queue: d.Queue, Tool: d.Tool, Input: input,
			IdempotencyKey: step.IdempotencyKey, Idempotent: pol.Idempotent, Retry: pol.Retry})
	if err != nil {
		return state, x.interrupted(ctx, err)
	}
	x.state = st
	x.log.Debug("tool dispatched to workers", "step_key", step.Key, "queue", d.Queue, "tool", d.Tool)
	return st, nil
}

// inlineRetryMax is the longest retry delay a worker sleeps through while
// holding the lease; longer delays park the run in WAITING.
const inlineRetryMax = 2 * time.Second

// stepFailed applies the retry/idempotency rules (D5, D6) to a failed step.
// It returns the state with the run still RUNNING when execution should go on.
func (x *execution) stepFailed(ctx context.Context, ag agent.Agent, state *events.RunState, step *events.StepState, err error) (*events.RunState, error) {
	key := step.Key
	se := &agent.StepError{Info: events.ErrorInfo{Code: "step_error", Message: err.Error()}, FailRun: true}
	errors.As(err, &se)
	pol := ag.Policy(step)
	log := x.log.With("step_key", key, "attempt", step.Attempt, "error_code", se.Info.Code)

	switch {
	case se.Ambiguous && !pol.Idempotent:
		log.Debug("non-idempotent step outcome unknown; suspending for reconciliation", "err", err)
		state, err = x.append(ctx,
			events.MustNew(events.StepUnknown, events.StepRefPayload{StepKey: key, Reason: se.Info.Message}),
			events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "reconciliation_required"}))
		if err != nil {
			return state, x.interrupted(ctx, err)
		}
		return state, nil

	case se.Retryable && !pol.Retry.Exhausted(step.Attempt):
		delay := pol.Retry.Delay(step.Attempt, se.RetryAfter)
		now, nerr := x.e.Store.Now(ctx)
		if nerr != nil {
			return state, x.interrupted(ctx, nerr)
		}
		retryAt := now.Add(delay)
		log.Debug("step failed; retry scheduled", "delay_ms", delay.Milliseconds(), "err", err)
		state, err = x.append(ctx, events.MustNew(events.StepRetryScheduled, events.StepRetryScheduledPayload{
			StepKey: key, RetryAt: retryAt, Error: se.Info}))
		if err != nil {
			return state, x.interrupted(ctx, err)
		}
		if delay > inlineRetryMax {
			state, err = x.append(ctx, events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: "retry:" + key, Until: &retryAt}))
			if err != nil {
				return state, x.interrupted(ctx, err)
			}
			return state, nil
		}
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return state, x.interrupted(ctx, ctx.Err())
		case <-t.C:
		}
		state, err = x.append(ctx, events.MustNew(events.StepRequeued, events.StepRefPayload{StepKey: key, Reason: "retry"}))
		if err != nil {
			return state, x.interrupted(ctx, err)
		}
		return state, nil

	default:
		log.Debug("step failed", "fail_run", se.FailRun, "err", err)
		evs := []events.Event{events.MustNew(events.StepFailed, events.StepFailedPayload{StepKey: key, Error: se.Info})}
		if se.FailRun {
			evs = append(evs, events.MustNew(events.RunFailed, events.RunFailedPayload{Error: se.Info}))
		}
		state, err = x.append(ctx, evs...)
		if err != nil {
			return state, x.interrupted(ctx, err)
		}
		return state, nil
	}
}

// append journals evs and returns the run's new state; after an error, the
// last committed one.
func (x *execution) append(ctx context.Context, evs ...events.Event) (*events.RunState, error) {
	st, err := x.e.Store.AppendEventsFrom(ctx, x.lease.TenantID, x.lease.RunID, &x.lease.Token, x.state, evs)
	if err == nil {
		x.state = st
	}
	return x.state, err
}

// interrupted maps an error that stopped execution to what the worker needs:
// the context cause when ctx ended (handling user cancellation here), or err.
func (x *execution) interrupted(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	cause := context.Cause(ctx)
	if errors.Is(cause, ErrCancelRequested) {
		_, aerr := x.append(context.WithoutCancel(ctx), events.MustNew(events.RunCancelled, events.ReasonPayload{Reason: "user_requested"}))
		if aerr != nil {
			return aerr
		}
		x.log.Debug("run cancelled")
		return nil
	}
	return cause
}

func firstReady(s *events.RunState) *events.StepState {
	for _, st := range s.Steps {
		if st.Status == domain.StepReady {
			return st
		}
	}
	return nil
}

func limitExceeded(s *events.RunState) string {
	if s.Limits.MaxSteps != nil && len(s.Steps) >= *s.Limits.MaxSteps {
		return "limit_exceeded:max_steps"
	}
	if s.Limits.MaxCost != nil && s.CostUSD >= *s.Limits.MaxCost {
		return "limit_exceeded:max_cost"
	}
	if s.Limits.MaxDurationSeconds != nil && s.StartedAt != nil &&
		time.Since(*s.StartedAt) > time.Duration(*s.Limits.MaxDurationSeconds)*time.Second {
		return "limit_exceeded:max_duration"
	}
	return ""
}
