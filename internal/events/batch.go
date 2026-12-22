package events

import (
	"strings"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

// DefaultMaxParallelTools is how many tool calls of one run may be in
// progress at once when the agent's configuration does not say.
const DefaultMaxParallelTools = 10

// Batch is the tool steps of the latest model reply, in the order of the
// calls: those scheduled after the last model call. Every open tool step is
// one of them, since the model is not called again before they all end.
func (s *RunState) Batch() []*StepState {
	i := len(s.Steps)
	for i > 0 && s.Steps[i-1].Type == domain.StepToolCall {
		i--
	}
	return s.Steps[i:]
}

// InProgress is how many calls of the batch are being executed now, by the
// lease holder or by tool workers. A sleep takes no capacity.
func (s *RunState) InProgress() int {
	n := 0
	for _, st := range s.Batch() {
		if st.Until == nil && (st.Status == domain.StepRunning || st.Status == domain.StepRetrying && st.Dispatched) {
			n++
		}
	}
	return n
}

// HasFreeSlot reports whether one more call of the batch may start.
func (s *RunState) HasFreeSlot() bool { return s.InProgress() < max(s.MaxParallelTools, 1) }

// Rest is where a run with open tool calls stands when no worker can do
// anything for it now: it is parked there until something else happens.
type Rest struct {
	Status domain.RunStatus // WAITING or SUSPENDED
	Reason string
	Until  *time.Time // WAITING: when to wake it, if a clock decides
	// Retry says Until is a retry backing off in the worker, which may be
	// short enough to wait for without releasing the run.
	Retry bool
}

// Resting decides, from the open tool calls alone, whether the run has to be
// parked and how. Nil means there is something a worker can do now (or there
// are no open calls, and the model is next). The engine and every other
// writer use it under the run's row lock, so they agree on who resumes a run
// (docs/decisions.md, "Parallel tool calls").
func (s *RunState) Resting() *Rest {
	var (
		retry, timer     *StepState
		unknown, pending bool
		tasks            []*StepState
		open             int
		free             = s.HasFreeSlot()
	)
	earlier := func(cur, st *StepState, at func(*StepState) *time.Time) *StepState {
		if cur == nil || at(st).Before(*at(cur)) {
			return st
		}
		return cur
	}
	for _, st := range s.Batch() {
		if st.Status.Terminal() {
			continue
		}
		open++
		switch {
		case st.Status == domain.StepUnknown:
			unknown = true
		case st.Status == domain.StepReady:
			switch {
			case st.Approval != nil && st.Approval.Status == ApprovalPending:
				pending = true
			case st.Approval != nil && st.Approval.Status == ApprovalRejected, free:
				return nil // the rejection to record, or the call to start
			}
		case st.Dispatched && st.Until != nil:
			timer = earlier(timer, st, func(st *StepState) *time.Time { return st.Until })
		case st.Dispatched:
			tasks = append(tasks, st)
		case st.Status == domain.StepRetrying && st.RetryAt != nil:
			retry = earlier(retry, st, func(st *StepState) *time.Time { return st.RetryAt })
		default:
			return nil // held by the worker, or left behind by one that died
		}
	}
	switch {
	case open == 0:
		return nil
	case retry != nil:
		return &Rest{Status: domain.RunWaiting, Reason: "retry:" + retry.Key, Until: retry.RetryAt, Retry: true}
	case unknown:
		return &Rest{Status: domain.RunSuspended, Reason: "reconciliation_required"}
	case pending:
		return &Rest{Status: domain.RunSuspended, Reason: "approval_required"}
	case timer != nil:
		return &Rest{Status: domain.RunWaiting, Reason: "sleep:" + timer.Key, Until: timer.Until}
	case len(tasks) == 1:
		return &Rest{Status: domain.RunWaiting, Reason: "tool:" + tasks[0].Key}
	case len(tasks) > 1:
		return &Rest{Status: domain.RunWaiting, Reason: "tools"}
	}
	return nil
}

// ParkedByWorker reports whether the run is parked because a worker failed to
// execute it, whatever its calls are doing. Resting does not apply then.
func (s *RunState) ParkedByWorker() bool {
	return (s.Status == domain.RunWaiting || s.Status == domain.RunSuspended) &&
		(s.SuspendReason == WorkerError || s.SuspendReason == DatabaseUnavailable)
}

// dispatchedByReason marks the step a journal from before STEP_DISPATCHED
// handed to tool workers: it was said only in the run's waiting reason.
func (s *RunState) dispatchedByReason(reason string) {
	key, ok := strings.CutPrefix(reason, "tool:")
	if !ok {
		return
	}
	if st, ok := s.Step(key); ok && st.Status == domain.StepRunning && !st.Dispatched {
		s.mutable(st).Dispatched = true
	}
}
