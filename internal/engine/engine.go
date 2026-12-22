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

// Deltas passes on the text of a model call while it is written. Nothing it
// does is journaled or affects the run.
type Deltas interface {
	// Open starts the text of one attempt, identified by the sequence of its
	// STEP_STARTED event. write never blocks; done ends the attempt.
	Open(runID uuid.UUID, stepKey string, seq int64) (write func(string), done func())
}

type Engine struct {
	// Deltas, if set, receives model replies as they are written.
	Deltas Deltas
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

	if err := x.recoverInterrupted(ctx, ag); err != nil || x.state.Status != domain.RunRunning {
		return err
	}

	for x.state.Status == domain.RunRunning {
		state = x.state
		if ctx.Err() != nil {
			return x.interrupted(ctx, ctx.Err())
		}
		if state.CancelRequested {
			return x.cancelled(ctx)
		}

		if hasOpen(state.Batch()) {
			if err := x.runBatch(ctx, ag); err != nil {
				return err
			}
			continue
		}
		if step := openStep(state); step != nil {
			if err := x.runStep(ctx, ag, step); err != nil {
				return err
			}
			continue
		}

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
			if err := x.schedule(ctx, action); err != nil {
				return err
			}
		default:
			return fmt.Errorf("agent returned unknown action %d", action.Kind)
		}
	}
	return nil
}

// schedule journals the next step, or every tool call of a reply at once
// when the run allows them to run together. max_steps admits only what fits;
// the rest are asked for again, and suspend the run then.
func (x *execution) schedule(ctx context.Context, action agent.Action) error {
	specs := []agent.StepSpec{action.Step}
	if x.state.MaxParallelTools > 1 {
		specs = append(specs, action.More...)
	}
	if limit := x.state.Limits.MaxSteps; limit != nil {
		specs = specs[:min(len(specs), *limit-len(x.state.Steps))]
	}
	evs := make([]events.Event, len(specs))
	for i, sp := range specs {
		evs[i] = events.MustNew(events.StepScheduled, events.StepScheduledPayload{
			StepKey: sp.Key, StepID: uuid.Must(uuid.NewV7()), StepType: sp.Type,
			Name: sp.Name, Input: sp.Input,
			IdempotencyKey: x.lease.RunID.String() + ":" + sp.Key,
		})
	}
	if _, err := x.append(ctx, evs...); err != nil {
		return x.interrupted(ctx, err)
	}
	return nil
}

// runStep advances the one open step that is not a tool call (a model call):
// it runs it, or waits out its retry.
func (x *execution) runStep(ctx context.Context, ag agent.Agent, step *events.StepState) error {
	key := step.Key
	switch step.Status {
	case domain.StepUnknown:
		_, err := x.append(ctx, events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "reconciliation_required"}))
		return err
	case domain.StepRetrying:
		return x.awaitRetry(ctx, step)
	}
	state, err := x.append(ctx, events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: key}))
	if err != nil {
		return x.interrupted(ctx, err)
	}
	step, _ = state.Step(key)
	start := time.Now()
	runCtx, done := ctx, func() {}
	if x.e.Deltas != nil && step.Type == domain.StepLLMCall {
		var write func(string)
		write, done = x.e.Deltas.Open(x.lease.RunID, key, state.LastSequence)
		runCtx = agent.WithDeltas(ctx, write)
	}
	out, usage, err := ag.RunStep(runCtx, state, step)
	done()
	if err != nil && ctx.Err() != nil {
		// The step was cut short (lease lost, cancel, shutdown). Its outcome
		// is unknown to the journal; recovery decides on the next claim.
		return x.interrupted(ctx, err)
	}
	o, err := x.outcome(ctx, ag, step, result{key: key, out: out, usage: usage, err: err, took: time.Since(start)})
	if err != nil {
		return x.interrupted(ctx, err)
	}
	if o.unknown {
		o.evs = append(o.evs, events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "reconciliation_required"}))
	}
	if _, err := x.append(ctx, o.evs...); err != nil {
		return x.interrupted(ctx, err)
	}
	return nil
}

// awaitRetry waits for a model call's retry: in place when it is short,
// otherwise by releasing the run until it is due.
func (x *execution) awaitRetry(ctx context.Context, step *events.StepState) error {
	now, err := x.e.Store.Now(ctx)
	if err != nil {
		return x.interrupted(ctx, err)
	}
	if step.RetryAt != nil {
		if wait := step.RetryAt.Sub(now); wait > inlineRetryMax {
			_, err := x.append(ctx, events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: "retry:" + step.Key, Until: step.RetryAt}))
			if err != nil {
				return x.interrupted(ctx, err)
			}
			return nil
		} else if err := sleepCtx(ctx, wait); err != nil {
			return x.interrupted(ctx, err)
		}
	}
	if _, err := x.append(ctx, events.MustNew(events.StepRequeued, events.StepRefPayload{StepKey: step.Key, Reason: "retry"})); err != nil {
		return x.interrupted(ctx, err)
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// recoverInterrupted applies D5 to steps a previous owner left RUNNING:
// idempotent steps are requeued; the others are marked UNKNOWN, for a person
// to reconcile. Each is judged on its own, and dispatched steps are not the
// lease holder's to judge.
func (x *execution) recoverInterrupted(ctx context.Context, ag agent.Agent) error {
	var evs []events.Event
	for _, st := range x.state.Steps {
		if st.Status != domain.StepRunning || st.Dispatched {
			continue
		}
		if !ag.Policy(st).Idempotent {
			evs = append(evs, events.MustNew(events.StepUnknown, events.StepRefPayload{StepKey: st.Key, Reason: "interrupted_non_idempotent"}))
			continue
		}
		evs = append(evs, events.MustNew(events.StepRequeued, events.StepRefPayload{StepKey: st.Key, Reason: "interrupted"}))
	}
	if len(evs) == 0 {
		return nil
	}
	x.log.Debug("recovering interrupted steps", "events", len(evs))
	if _, err := x.append(ctx, evs...); err != nil {
		return x.interrupted(ctx, err)
	}
	return nil
}

// inlineRetryMax is the longest retry delay a worker sleeps through while
// holding the lease; longer delays park the run in WAITING.
const inlineRetryMax = 2 * time.Second

// result is what running one step gave.
type result struct {
	key   string
	out   json.RawMessage
	usage *events.Usage
	err   error
	took  time.Duration
}

// outcome is what to journal for it.
type outcome struct {
	evs     []events.Event
	task    *store.NewTask
	unknown bool // the step is left UNKNOWN
}

// outcome applies the retry and idempotency rules (D5, D6) to one result.
func (x *execution) outcome(ctx context.Context, ag agent.Agent, step *events.StepState, r result) (outcome, error) {
	key := step.Key
	log := x.log.With("step_key", key, "attempt", step.Attempt)
	completed := func(out json.RawMessage, usage *events.Usage) events.Event {
		return events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: key, Output: out, Usage: usage})
	}
	if r.err == nil {
		if r.usage != nil && r.usage.LatencyMS == 0 {
			r.usage.LatencyMS = r.took.Milliseconds()
		}
		log.Debug("step completed", "duration_ms", r.took.Milliseconds())
		return outcome{evs: []events.Event{completed(r.out, r.usage)}}, nil
	}

	var sl *agent.Sleep
	if errors.As(r.err, &sl) {
		now, err := x.e.Store.Now(ctx)
		if err != nil {
			return outcome{}, err
		}
		until := now.Add(sl.For)
		// With other calls of the reply still to resolve, the clock is one
		// more thing to wait for. Alone, the sleep is done and the run waits.
		if len(x.state.Batch()) > 1 {
			return outcome{evs: []events.Event{events.MustNew(events.StepDispatched, events.StepDispatchedPayload{StepKey: key, Until: &until})}}, nil
		}
		return outcome{evs: []events.Event{
			completed(sleptOutput(until), nil),
			events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: "sleep:" + key, Until: &until}),
		}}, nil
	}

	pol := ag.Policy(step)
	var d *agent.Deferred
	if errors.As(r.err, &d) {
		input := d.Input
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		log.Debug("tool dispatched to workers", "queue", d.Queue, "tool", d.Tool)
		return outcome{
			evs: []events.Event{events.MustNew(events.StepDispatched, events.StepDispatchedPayload{StepKey: key})},
			task: &store.NewTask{StepKey: key, Queue: d.Queue, Tool: d.Tool, Input: input,
				IdempotencyKey: step.IdempotencyKey, Idempotent: pol.Idempotent, Retry: pol.Retry},
		}, nil
	}

	se := &agent.StepError{Info: events.ErrorInfo{Code: "step_error", Message: r.err.Error()}, FailRun: true}
	errors.As(r.err, &se)
	log = log.With("error_code", se.Info.Code)
	switch {
	case se.Ambiguous && !pol.Idempotent:
		log.Debug("non-idempotent step outcome unknown; it needs reconciliation", "err", r.err)
		return outcome{unknown: true, evs: []events.Event{
			events.MustNew(events.StepUnknown, events.StepRefPayload{StepKey: key, Reason: se.Info.Message})}}, nil

	case se.Retryable && pol.RateLimitWait > 0 && events.IsThrottle(se.Info.Code):
		return x.throttled(ctx, step, pol, se)

	case se.Retryable && !pol.Retry.Exhausted(counted(step, pol)):
		delay := pol.Retry.Delay(counted(step, pol), se.RetryAfter)
		now, err := x.e.Store.Now(ctx)
		if err != nil {
			return outcome{}, err
		}
		log.Debug("step failed; retry scheduled", "delay_ms", delay.Milliseconds(), "err", r.err)
		return outcome{evs: []events.Event{events.MustNew(events.StepRetryScheduled, events.StepRetryScheduledPayload{
			StepKey: key, RetryAt: now.Add(delay), Error: se.Info})}}, nil
	}
	log.Debug("step failed", "fail_run", se.FailRun, "err", r.err)
	evs := []events.Event{events.MustNew(events.StepFailed, events.StepFailedPayload{StepKey: key, Error: se.Info})}
	if se.FailRun {
		evs = append(evs, events.MustNew(events.RunFailed, events.RunFailedPayload{Error: se.Info}))
	}
	return outcome{evs: evs}, nil
}

// counted is the attempts that use up pol.Retry's: waiting out a throttled
// provider does not, when it is limited by time instead.
func counted(step *events.StepState, pol agent.StepPolicy) int {
	if pol.RateLimitWait > 0 {
		return step.Attempt - step.Throttled
	}
	return step.Attempt
}

// throttled schedules another attempt of a model call the provider could not
// take, until pol.RateLimitWait has passed since it first said so. The run's
// max_duration still applies: a wait that would outlast it suspends the run.
func (x *execution) throttled(ctx context.Context, step *events.StepState, pol agent.StepPolicy, se *agent.StepError) (outcome, error) {
	now, err := x.e.Store.Now(ctx)
	if err != nil {
		return outcome{}, err
	}
	since := now
	if step.ThrottledSince != nil {
		since = *step.ThrottledSince
	}
	log := x.log.With("step_key", step.Key, "attempt", step.Attempt, "error_code", se.Info.Code)
	left := since.Add(pol.RateLimitWait).Sub(now)
	if left <= 0 || se.RetryAfter > left {
		info := se.Info
		info.Message = fmt.Sprintf("%s (gave up: rate_limit_max_wait_seconds is %d)", info.Message, int(pol.RateLimitWait.Seconds()))
		log.Debug("step failed; the provider was unavailable for too long")
		return outcome{evs: []events.Event{
			events.MustNew(events.StepFailed, events.StepFailedPayload{StepKey: step.Key, Error: info}),
			events.MustNew(events.RunFailed, events.RunFailedPayload{Error: info}),
		}}, nil
	}
	// The last attempt is made when the budget ends, not past it.
	delay := min(pol.RateLimitRetry.Delay(step.Throttled+1, se.RetryAfter), left)
	retryAt := now.Add(delay)
	evs := []events.Event{events.MustNew(events.StepRetryScheduled, events.StepRetryScheduledPayload{
		StepKey: step.Key, RetryAt: retryAt, Error: se.Info})}
	if d, start := x.state.Limits.MaxDurationSeconds, x.state.StartedAt; d != nil && start != nil &&
		retryAt.After(start.Add(time.Duration(*d)*time.Second)) {
		evs = append(evs, events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "limit_exceeded:max_duration"}))
	}
	log.Debug("provider unavailable; retry scheduled", "delay_ms", delay.Milliseconds())
	return outcome{evs: evs}, nil
}

func sleptOutput(until time.Time) json.RawMessage {
	out, _ := json.Marshal(map[string]any{"slept_until": until})
	return out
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

func (x *execution) cancelled(ctx context.Context) error {
	_, err := x.append(context.WithoutCancel(ctx), events.MustNew(events.RunCancelled, events.ReasonPayload{Reason: "user_requested"}))
	return err
}

func hasOpen(steps []*events.StepState) bool {
	for _, st := range steps {
		if !st.Status.Terminal() {
			return true
		}
	}
	return false
}

// openStep is the unfinished step that is not a tool call, if any.
func openStep(s *events.RunState) *events.StepState {
	for i := len(s.Steps) - 1; i >= 0; i-- {
		if st := s.Steps[i]; st.Type != domain.StepToolCall && !st.Status.Terminal() {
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
