package events

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

// Only consecutive worker errors count: a step that ends, or a person who
// resumes the run, starts the count again. A timer does not.
func TestWorkerErrorsCountUntilProgress(t *testing.T) {
	s := NewRunState(uuid.New())
	apply := func(want int, evs ...Event) {
		t.Helper()
		for _, e := range evs {
			e.Sequence, e.CreatedAt = s.LastSequence+1, time.Now()
			if err := s.Apply(e); err != nil {
				t.Fatal(err)
			}
		}
		if s.WorkerErrors != want {
			t.Fatalf("WorkerErrors = %d, want %d", s.WorkerErrors, want)
		}
	}
	started := MustNew(RunStarted, RunStartedPayload{})
	parked := MustNew(RunWaiting, ReasonPayload{Reason: WorkerError})
	resumed := MustNew(RunResumed, ReasonPayload{Reason: "timer_due"})
	step := MustNew(StepStarted, StepRefPayload{StepKey: "llm:1"})

	apply(1, MustNew(RunCreated, RunCreatedPayload{}), started, parked)
	apply(2, resumed, started, parked)
	apply(2, resumed, started,
		MustNew(StepScheduled, StepScheduledPayload{StepKey: "llm:1", StepID: uuid.New(), StepType: domain.StepLLMCall, IdempotencyKey: "k"}), step)
	apply(0, MustNew(StepCompleted, StepCompletedPayload{StepKey: "llm:1"}))
	apply(1, parked)
	apply(1, resumed, started, MustNew(RunWaiting, ReasonPayload{Reason: DatabaseUnavailable}))
	apply(1, resumed, started, MustNew(RunSuspended, ReasonPayload{Reason: WorkerError}))
	apply(0, MustNew(RunResumed, ReasonPayload{Reason: "user_resumed"}))
}
