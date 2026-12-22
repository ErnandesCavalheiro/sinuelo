package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/agent"
	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// refreshEvery is how often a worker busy with calls of its own looks for
// what others recorded: an approval decided, or a task done that frees a slot.
const refreshEvery = 500 * time.Millisecond

// batch drives the open tool calls of one reply (docs/decisions.md,
// "Parallel tool calls"). Calls run in their own goroutines; only the
// execution's goroutine writes the journal.
type batch struct {
	*execution
	ag      agent.Agent
	results chan result
	running map[string]bool // calls in this worker's goroutines
	wg      sync.WaitGroup
	callCtx context.Context
}

// runBatch returns when every call of the reply has ended, or the run is no
// longer RUNNING (parked, failed, cancelled), or on an error.
func (x *execution) runBatch(ctx context.Context, ag agent.Agent) error {
	callCtx, stop := context.WithCancel(ctx)
	// Room for every call, so that none blocks on reporting.
	b := &batch{execution: x, ag: ag, results: make(chan result, len(x.state.Batch())), running: map[string]bool{}, callCtx: callCtx}
	// Every way out stops the calls still running and waits for them.
	defer func() {
		stop()
		b.wg.Wait()
	}()

	err := b.drive(ctx)
	if ctx.Err() == nil && (err != nil || !x.state.CancelRequested) {
		return err
	}
	// Stopped from outside: what has already finished is still recorded, so
	// that it is not repeated or left unknown.
	stop()
	b.collect(context.WithoutCancel(ctx))
	if ctx.Err() == nil && x.state.Status == domain.RunRunning {
		return x.cancelled(ctx)
	}
	return x.interrupted(ctx, ctx.Err())
}

func (b *batch) drive(ctx context.Context) error {
	for {
		state := b.state
		if state.Status != domain.RunRunning || state.CancelRequested || ctx.Err() != nil {
			return nil
		}
		now, err := b.clock(ctx)
		if err != nil {
			return err
		}
		if evs := b.settle(now); len(evs) > 0 {
			if err := b.record(ctx, now, evs, nil); err != nil {
				return err
			}
			continue
		}
		if keys := b.startable(); len(keys) > 0 {
			if err := b.start(ctx, now, keys); err != nil {
				return err
			}
			continue
		}
		if !hasOpen(state.Batch()) {
			return nil
		}
		if len(b.running) == 0 {
			rest := state.Resting()
			if rest == nil || !rest.Retry || rest.Until.Sub(now) > inlineRetryMax {
				seq := state.LastSequence
				if err := b.record(ctx, now, nil, nil); err != nil {
					return err
				}
				if b.state.Status == domain.RunRunning && b.state.LastSequence == seq {
					return fmt.Errorf("run has open tool calls and nothing to do for them")
				}
				continue
			}
		}
		if err := b.wait(ctx, now); err != nil {
			return err
		}
	}
}

// clock reads the database clock only when a deadline is pending.
func (b *batch) clock(ctx context.Context) (time.Time, error) {
	for _, st := range b.state.Batch() {
		if st.RetryAt != nil || st.Until != nil {
			return b.e.Store.Now(ctx)
		}
	}
	return time.Time{}, nil
}

// settle is what can be journaled without executing anything.
func (b *batch) settle(now time.Time) []events.Event {
	var evs []events.Event
	for _, st := range b.state.Batch() {
		switch {
		case st.Status == domain.StepReady && b.ag.Policy(st).RequiresApproval:
			switch ap := st.Approval; {
			case ap == nil:
				evs = append(evs, approvalRequest(st))
			case ap.Status == events.ApprovalRejected:
				msg := "a human rejected this action"
				if ap.Comment != "" {
					msg += ": " + ap.Comment
				}
				evs = append(evs, events.MustNew(events.StepFailed, events.StepFailedPayload{StepKey: st.Key,
					Error: events.ErrorInfo{Code: "approval_rejected", Message: msg}}))
			}
		case st.Status == domain.StepRetrying && !st.Dispatched && st.RetryAt != nil && !st.RetryAt.After(now):
			evs = append(evs, events.MustNew(events.StepRequeued, events.StepRefPayload{StepKey: st.Key, Reason: "retry"}))
		case st.Status == domain.StepRunning && st.Until != nil && !st.Until.After(now):
			evs = append(evs, events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: st.Key, Output: sleptOutput(*st.Until)}))
		}
	}
	return evs
}

func approvalRequest(st *events.StepState) events.Event {
	var in struct {
		Tool  string          `json:"tool"`
		Input json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal(st.Input, &in)
	if in.Tool == "" {
		in.Tool = st.Name
	}
	return events.MustNew(events.ApprovalRequested, events.ApprovalRequestedPayload{
		ApprovalID: uuid.Must(uuid.NewV7()), StepKey: st.Key, Tool: in.Tool, Input: in.Input})
}

// startable is the calls to start now, in the order of the reply, up to the
// run's limit.
func (b *batch) startable() []string {
	free := max(b.state.MaxParallelTools, 1) - b.state.InProgress()
	var keys []string
	for _, st := range b.state.Batch() {
		if len(keys) >= free {
			break
		}
		if st.Status != domain.StepReady {
			continue
		}
		if b.ag.Policy(st).RequiresApproval && (st.Approval == nil || st.Approval.Status != events.ApprovalApproved) {
			continue
		}
		keys = append(keys, st.Key)
	}
	return keys
}

// start journals STEP_STARTED for every call before any of them runs, then
// runs those that only hand work over in line and the rest concurrently.
func (b *batch) start(ctx context.Context, now time.Time, keys []string) error {
	evs := make([]events.Event, len(keys))
	for i, key := range keys {
		evs[i] = events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: key})
	}
	state, err := b.append(ctx, evs...)
	if err != nil {
		return err
	}

	var (
		immediate []*events.StepState
		done      []events.Event
		tasks     []store.NewTask
	)
	for _, key := range keys {
		step, _ := state.Step(key)
		if b.ag.Policy(step).Immediate {
			immediate = append(immediate, step)
			continue
		}
		b.running[key] = true
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			start := time.Now()
			out, usage, err := b.ag.RunStep(b.callCtx, state, step)
			r := result{key: step.Key, out: out, usage: usage, err: err, took: time.Since(start)}
			if err != nil && b.callCtx.Err() != nil {
				r.err = errCutShort
			}
			b.results <- r
		}()
	}
	if len(immediate) == 0 {
		return nil
	}
	for _, step := range immediate {
		out, usage, err := b.ag.RunStep(ctx, state, step)
		o, err := b.outcome(ctx, b.ag, step, result{key: step.Key, out: out, usage: usage, err: err})
		if err != nil {
			return err
		}
		done = append(done, o.evs...)
		if o.task != nil {
			tasks = append(tasks, *o.task)
		}
	}
	return b.record(ctx, now, done, tasks)
}

var errCutShort = errors.New("call cut short")

// record appends what happened, with the tasks it dispatches. With no call
// left running here, the same transaction parks the run if there is nothing
// more to do, deciding on the state under the run's lock: a task that just
// reported is seen.
func (b *batch) record(ctx context.Context, now time.Time, evs []events.Event, tasks []store.NewTask) error {
	var park func(*events.RunState) []events.Event
	if len(b.running) == 0 {
		park = func(s *events.RunState) []events.Event {
			if s.Status != domain.RunRunning || s.CancelRequested {
				return nil
			}
			rest := s.Resting()
			if rest == nil || rest.Retry && rest.Until.Sub(now) <= inlineRetryMax {
				return nil
			}
			t := events.RunSuspended
			if rest.Status == domain.RunWaiting {
				t = events.RunWaiting
			}
			return []events.Event{events.MustNew(t, events.ReasonPayload{Reason: rest.Reason, Until: rest.Until})}
		}
	}
	st, err := b.e.Store.AppendWithTasks(ctx, b.lease.TenantID, b.lease.RunID, &b.lease.Token, b.state, evs, tasks, park)
	if err != nil {
		return err
	}
	b.state = st
	return nil
}

// wait blocks until a call ends, a deadline is due, or it is time to look for
// news from others, and records what ended.
func (b *batch) wait(ctx context.Context, now time.Time) error {
	var due, refresh <-chan time.Time
	var next *time.Time
	external := false
	for _, st := range b.state.Batch() {
		for _, at := range []*time.Time{st.RetryAt, st.Until} {
			if at != nil && !st.Status.Terminal() && (!st.Dispatched || st.Until != nil) && (next == nil || at.Before(*next)) {
				next = at
			}
		}
		external = external || (st.Dispatched && st.Until == nil && !st.Status.Terminal()) ||
			(st.Approval != nil && st.Approval.Status == events.ApprovalPending)
	}
	if next != nil {
		t := time.NewTimer(max(next.Sub(now), time.Millisecond))
		defer t.Stop()
		due = t.C
	}
	if external && len(b.running) > 0 {
		t := time.NewTimer(refreshEvery)
		defer t.Stop()
		refresh = t.C
	}

	select {
	case <-ctx.Done():
	case <-due:
	case <-refresh:
		st, err := b.e.Store.Refresh(ctx, b.lease.TenantID, b.state)
		if err != nil {
			return err
		}
		b.state = st
	case r := <-b.results:
		ready := []result{r}
		for more := true; more; {
			select {
			case r := <-b.results:
				ready = append(ready, r)
			default:
				more = false
			}
		}
		if ctx.Err() != nil {
			// Put aside for runBatch, which records what succeeded.
			return b.recordSuccesses(context.WithoutCancel(ctx), ready)
		}
		var evs []events.Event
		for _, r := range ready {
			delete(b.running, r.key)
			step, ok := b.state.Step(r.key)
			if !ok {
				return fmt.Errorf("no step %s", r.key)
			}
			o, err := b.outcome(ctx, b.ag, step, r)
			if err != nil {
				return err
			}
			evs = append(evs, o.evs...)
			if o.evs[len(o.evs)-1].Type == events.RunFailed {
				break // nothing can follow it
			}
		}
		return b.record(ctx, now, evs, nil)
	}
	return nil
}

func (b *batch) recordSuccesses(ctx context.Context, rs []result) error {
	var evs []events.Event
	for _, r := range rs {
		delete(b.running, r.key)
		if r.err == nil {
			evs = append(evs, events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: r.key, Output: r.out, Usage: r.usage}))
		}
	}
	if len(evs) == 0 {
		return nil
	}
	_, err := b.append(ctx, evs...)
	return err
}

// collect waits for the calls, which have been told to stop, and records the
// ones that succeeded anyway. After a lost lease the append is refused.
func (b *batch) collect(ctx context.Context) {
	b.wg.Wait()
	var rs []result
	for len(b.results) > 0 {
		rs = append(rs, <-b.results)
	}
	if err := b.recordSuccesses(ctx, rs); err != nil && !errors.Is(err, store.ErrLeaseLost) {
		b.log.Warn("could not record calls that had finished", "err", err)
	}
}
