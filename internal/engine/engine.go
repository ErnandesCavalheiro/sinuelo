// Package engine executes one leased run: it recovers interrupted steps, asks
// the agent for the next action and journals every transition with the
// worker's fencing token.
package engine

import (
	"context"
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
	state, err := e.Store.RebuildState(ctx, lease.TenantID, lease.RunID)
	if err != nil {
		return x.interrupted(ctx, err)
	}
	ag, err := e.Agents.Build(snapshot)
	if err != nil {
		_, aerr := x.append(ctx, events.MustNew(events.RunFailed, events.RunFailedPayload{
			Error: events.ErrorInfo{Code: "agent_config", Message: err.Error()}}))
		return aerr
	}

	if state, err = x.recoverInterrupted(ctx, state); err != nil || state.Status != domain.RunRunning {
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
					x.log.Info("run completed", "steps", len(state.Steps), "cost_usd", state.CostUSD)
				}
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

		if state, err = x.runStep(ctx, ag, state, step.Key); err != nil || state.Status != domain.RunRunning {
			return err
		}
	}
}

func (x *execution) runStep(ctx context.Context, ag agent.Agent, state *events.RunState, key string) (*events.RunState, error) {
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
		info := events.ErrorInfo{Code: "step_error", Message: err.Error()}
		var se *agent.StepError
		if errors.As(err, &se) {
			info = se.Info
		}
		log.Warn("step failed", "error_code", info.Code, "err", err)
		state, err = x.append(ctx,
			events.MustNew(events.StepFailed, events.StepFailedPayload{StepKey: key, Error: info}),
			events.MustNew(events.RunFailed, events.RunFailedPayload{Error: info}))
		if err != nil {
			return state, x.interrupted(ctx, err)
		}
		return state, nil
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
// repeatable steps are requeued; tool calls (not known to be idempotent yet)
// are marked UNKNOWN and the run is suspended for reconciliation.
func (x *execution) recoverInterrupted(ctx context.Context, state *events.RunState) (*events.RunState, error) {
	var evs []events.Event
	suspend := false
	for _, st := range state.Steps {
		if st.Status != domain.StepRunning {
			continue
		}
		if st.Type == domain.StepToolCall {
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
	x.log.Info("recovering interrupted steps", "events", len(evs), "suspend", suspend)
	st, err := x.append(ctx, evs...)
	if err != nil {
		return state, x.interrupted(ctx, err)
	}
	return st, nil
}

func (x *execution) append(ctx context.Context, evs ...events.Event) (*events.RunState, error) {
	return x.e.Store.AppendEvents(ctx, x.lease.TenantID, x.lease.RunID, &x.lease.Token, evs)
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
		x.log.Info("run cancelled")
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
