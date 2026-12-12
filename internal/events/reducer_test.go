package events

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

type journal struct {
	t   *testing.T
	run uuid.UUID
	evs []Event
}

func newJournal(t *testing.T) *journal {
	j := &journal{t: t, run: uuid.New()}
	j.add(RunCreated, RunCreatedPayload{AgentID: uuid.New(), AgentVersion: 1, Input: json.RawMessage(`{"message":"hi"}`)})
	return j
}

func (j *journal) add(typ Type, payload any) *journal {
	e := MustNew(typ, payload)
	e.RunID = j.run
	e.Sequence = int64(len(j.evs) + 1)
	e.CreatedAt = time.Unix(1_700_000_000+int64(len(j.evs)), 0).UTC()
	j.evs = append(j.evs, e)
	return j
}

func (j *journal) schedule(key string) *journal {
	return j.add(StepScheduled, StepScheduledPayload{
		StepKey: key, StepID: uuid.New(), StepType: domain.StepLLMCall, Name: key,
		IdempotencyKey: j.run.String() + ":" + key,
	})
}

func (j *journal) reduce() *RunState {
	j.t.Helper()
	s, err := Reduce(j.run, j.evs)
	if err != nil {
		j.t.Fatalf("reduce: %v", err)
	}
	return s
}

func (j *journal) mustFail() error {
	j.t.Helper()
	_, err := Reduce(j.run, j.evs)
	if err == nil {
		j.t.Fatalf("expected reduce to fail")
	}
	if !errors.Is(err, ErrInvalidEvent) {
		j.t.Fatalf("error %v does not wrap ErrInvalidEvent", err)
	}
	return err
}

func TestHappyPath(t *testing.T) {
	j := newJournal(t).
		add(RunStarted, RunStartedPayload{WorkerID: "w1", FencingToken: 1}).
		schedule("llm:1").
		add(StepStarted, StepRefPayload{StepKey: "llm:1"}).
		add(StepCompleted, StepCompletedPayload{StepKey: "llm:1", Output: json.RawMessage(`"ok"`), Usage: &Usage{CostUSD: 0.01}}).
		schedule("llm:2").
		add(StepStarted, StepRefPayload{StepKey: "llm:2"}).
		add(StepCompleted, StepCompletedPayload{StepKey: "llm:2", Output: json.RawMessage(`"done"`), Usage: &Usage{CostUSD: 0.02}}).
		add(RunCompleted, RunCompletedPayload{Output: json.RawMessage(`{"answer":"done"}`)})

	s := j.reduce()
	if s.Status != domain.RunCompleted {
		t.Fatalf("status = %s", s.Status)
	}
	if s.StepsCompleted() != 2 || len(s.Steps) != 2 {
		t.Fatalf("steps completed=%d total=%d", s.StepsCompleted(), len(s.Steps))
	}
	if s.CostUSD < 0.0299 || s.CostUSD > 0.0301 {
		t.Fatalf("cost = %v", s.CostUSD)
	}
	if s.LastSequence != int64(len(j.evs)) || s.StartedAt == nil || s.CompletedAt == nil {
		t.Fatalf("bad bookkeeping: %+v", s)
	}
	if st, _ := s.Step("llm:2"); st.Sequence != 2 || st.Attempt != 1 {
		t.Fatalf("step llm:2 = %+v", st)
	}
}

// Crash mid-step: lease expires, run recovered, step requeued and retried.
func TestRecoveryRequeuesInterruptedStep(t *testing.T) {
	j := newJournal(t).
		add(RunStarted, RunStartedPayload{WorkerID: "w1", FencingToken: 1}).
		schedule("llm:1").
		add(StepStarted, StepRefPayload{StepKey: "llm:1"}).
		add(StepCompleted, StepCompletedPayload{StepKey: "llm:1", Output: json.RawMessage(`1`)}).
		schedule("tool:2").
		add(StepStarted, StepRefPayload{StepKey: "tool:2"}).
		add(RunRecovered, RunRecoveredPayload{PreviousWorker: "w1", FencingToken: 1}).
		add(RunStarted, RunStartedPayload{WorkerID: "w2", FencingToken: 2}).
		add(StepRequeued, StepRefPayload{StepKey: "tool:2", Reason: "lease_expired"}).
		add(StepStarted, StepRefPayload{StepKey: "tool:2"}).
		add(StepCompleted, StepCompletedPayload{StepKey: "tool:2", Output: json.RawMessage(`2`)})

	s := j.reduce()
	first, _ := s.Step("llm:1")
	second, _ := s.Step("tool:2")
	if first.Attempt != 1 {
		t.Fatalf("completed step was re-run: attempt=%d", first.Attempt)
	}
	if second.Attempt != 2 || second.Status != domain.StepCompleted {
		t.Fatalf("interrupted step = %+v", second)
	}
}

func TestUnknownStepNeedsReconciliation(t *testing.T) {
	s := newJournal(t).
		add(RunStarted, RunStartedPayload{}).
		schedule("tool:1").
		add(StepStarted, StepRefPayload{StepKey: "tool:1"}).
		add(StepUnknown, StepRefPayload{StepKey: "tool:1", Reason: "non_idempotent_interrupted"}).
		add(RunSuspended, ReasonPayload{Reason: "reconciliation_required"}).
		reduce()
	if s.Status != domain.RunSuspended || s.SuspendReason != "reconciliation_required" {
		t.Fatalf("run = %s / %s", s.Status, s.SuspendReason)
	}
	if st, _ := s.Step("tool:1"); st.Status != domain.StepUnknown {
		t.Fatalf("step = %s", st.Status)
	}
}

func TestWaitAndResume(t *testing.T) {
	until := time.Now().Add(time.Hour).UTC()
	s := newJournal(t).
		add(RunStarted, RunStartedPayload{}).
		add(RunWaiting, ReasonPayload{Reason: "timer", Until: &until}).
		add(RunResumed, nil).
		reduce()
	if s.Status != domain.RunPending || s.WaitUntil != nil {
		t.Fatalf("after resume: %s %v", s.Status, s.WaitUntil)
	}
}

func TestCancelCancelsOpenSteps(t *testing.T) {
	s := newJournal(t).
		add(RunStarted, RunStartedPayload{}).
		schedule("llm:1").
		add(StepStarted, StepRefPayload{StepKey: "llm:1"}).
		add(RunCancelRequested, nil).
		add(RunCancelled, ReasonPayload{Reason: "user"}).
		reduce()
	st, _ := s.Step("llm:1")
	if s.Status != domain.RunCancelled || st.Status != domain.StepCancelled || !s.CancelRequested {
		t.Fatalf("run=%s step=%s", s.Status, st.Status)
	}
}

func TestInvalidJournals(t *testing.T) {
	cases := map[string]func(*journal){
		"step before run started": func(j *journal) { j.schedule("x") },
		"event after terminal": func(j *journal) {
			j.add(RunCancelled, nil).add(RunStarted, RunStartedPayload{})
		},
		"completed run with open step": func(j *journal) {
			j.add(RunStarted, RunStartedPayload{}).schedule("x").
				add(RunCompleted, RunCompletedPayload{})
		},
		"duplicate step key": func(j *journal) {
			j.add(RunStarted, RunStartedPayload{}).schedule("x").schedule("x")
		},
		"completed step restarted": func(j *journal) {
			j.add(RunStarted, RunStartedPayload{}).schedule("x").
				add(StepStarted, StepRefPayload{StepKey: "x"}).
				add(StepCompleted, StepCompletedPayload{StepKey: "x"}).
				add(StepStarted, StepRefPayload{StepKey: "x"})
		},
		"running step started twice": func(j *journal) {
			j.add(RunStarted, RunStartedPayload{}).schedule("x").
				add(StepStarted, StepRefPayload{StepKey: "x"}).
				add(StepStarted, StepRefPayload{StepKey: "x"})
		},
		"pending run completed": func(j *journal) { j.add(RunCompleted, RunCompletedPayload{}) },
		"unknown event type":    func(j *journal) { j.add("NOPE", nil) },
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			j := newJournal(t)
			build(j)
			_ = j.mustFail()
		})
	}
}

func TestSequenceGapRejected(t *testing.T) {
	j := newJournal(t).add(RunStarted, RunStartedPayload{})
	j.evs[1].Sequence = 3
	_ = j.mustFail()
}

func TestDirtyTracking(t *testing.T) {
	j := newJournal(t).add(RunStarted, RunStartedPayload{}).schedule("a").schedule("b")
	s := j.reduce()
	if len(s.DirtySteps()) != 0 {
		t.Fatal("Reduce must clear dirty set")
	}
	e := MustNew(StepStarted, StepRefPayload{StepKey: "b"})
	e.Sequence = s.LastSequence + 1
	if err := s.Apply(e); err != nil {
		t.Fatal(err)
	}
	if d := s.DirtySteps(); len(d) != 1 || d[0].Key != "b" {
		t.Fatalf("dirty = %v", d)
	}
}
