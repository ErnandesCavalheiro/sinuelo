package events

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

func reduced(t *testing.T, evs ...Event) *RunState {
	t.Helper()
	for i := range evs {
		evs[i].Sequence = int64(i + 1)
		evs[i].CreatedAt = time.Unix(int64(i), 0)
	}
	s, err := Reduce(uuid.New(), evs)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func scheduled(key string) Event {
	return MustNew(StepScheduled, StepScheduledPayload{StepKey: key, StepID: uuid.New(), StepType: domain.StepToolCall, Name: "t", IdempotencyKey: key})
}

// A journal written before parallel calls: one call at a time, and a task
// that only the run's waiting reason tells apart from a call in the worker.
func TestOldJournal(t *testing.T) {
	ref := StepRefPayload{StepKey: "tool:1:a"}
	s := reduced(t,
		MustNew(RunCreated, RunCreatedPayload{}),
		MustNew(RunStarted, RunStartedPayload{}),
		scheduled("tool:1:a"),
		MustNew(StepStarted, ref),
		MustNew(RunWaiting, ReasonPayload{Reason: "tool:tool:1:a"}),
	)
	st, _ := s.Step("tool:1:a")
	if s.MaxParallelTools != 0 || !st.Dispatched {
		t.Fatalf("max=%d dispatched=%v", s.MaxParallelTools, st.Dispatched)
	}
	if r := s.Resting(); r == nil || r.Status != domain.RunWaiting || r.Reason != "tool:tool:1:a" {
		t.Fatalf("resting = %+v", r)
	}
}

func TestResting(t *testing.T) {
	at := time.Unix(1000, 0)
	start := func(key string) []Event {
		return []Event{scheduled(key), MustNew(StepStarted, StepRefPayload{StepKey: key})}
	}
	head := []Event{MustNew(RunCreated, RunCreatedPayload{MaxParallelTools: 2}), MustNew(RunStarted, RunStartedPayload{})}
	dispatch := func(key string) []Event {
		return append(start(key), MustNew(StepDispatched, StepDispatchedPayload{StepKey: key}))
	}
	approval := []Event{scheduled("p"), MustNew(ApprovalRequested, ApprovalRequestedPayload{ApprovalID: uuid.New(), StepKey: "p"})}
	unknown := append(start("u"), MustNew(StepUnknown, StepRefPayload{StepKey: "u"}))
	retrying := append(start("r"), MustNew(StepRetryScheduled, StepRetryScheduledPayload{StepKey: "r", RetryAt: at}))
	sleeping := append(start("s"), MustNew(StepDispatched, StepDispatchedPayload{StepKey: "s", Until: &at}))

	for _, c := range []struct {
		name string
		evs  [][]Event
		want string
	}{
		{"queued with a free slot", [][]Event{dispatch("a"), {scheduled("b")}}, ""},
		{"queued with none free", [][]Event{dispatch("a"), dispatch("b"), {scheduled("c")}}, "WAITING tools"},
		{"a sleep takes no slot", [][]Event{dispatch("a"), sleeping, {scheduled("c")}}, ""},
		{"a call in the worker", [][]Event{start("a"), approval}, ""},
		{"a retry comes before a person", [][]Event{retrying, approval, unknown}, "WAITING retry:r"},
		{"a person comes before a sleep", [][]Event{sleeping, approval}, "SUSPENDED approval_required"},
		{"unknown first", [][]Event{approval, unknown, dispatch("a")}, "SUSPENDED reconciliation_required"},
		{"a sleep and a task", [][]Event{sleeping, dispatch("a")}, "WAITING sleep:s"},
		{"one task", [][]Event{dispatch("a")}, "WAITING tool:a"},
	} {
		evs := append([]Event{}, head...)
		for _, e := range c.evs {
			evs = append(evs, e...)
		}
		got := ""
		if r := reduced(t, evs...).Resting(); r != nil {
			got = string(r.Status) + " " + r.Reason
		}
		if got != c.want {
			t.Errorf("%s: resting %q, want %q", c.name, got, c.want)
		}
	}
}
