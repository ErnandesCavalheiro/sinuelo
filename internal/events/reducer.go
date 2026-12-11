package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

// ErrInvalidEvent is wrapped by every error Apply returns.
var ErrInvalidEvent = errors.New("invalid event")

// RunState is the projection of a run's journal. It is a pure function of the
// events: Reduce(journal) must always equal what the store persisted.
type RunState struct {
	RunID           uuid.UUID
	Status          domain.RunStatus
	AgentID         uuid.UUID
	AgentVersion    int
	Input           json.RawMessage
	Output          json.RawMessage
	Error           *ErrorInfo
	Limits          Limits
	SuspendReason   string
	WaitUntil       *time.Time
	CancelRequested bool
	CostUSD         float64
	LastSequence    int64
	CreatedAt       time.Time
	StartedAt       *time.Time
	CompletedAt     *time.Time

	Steps []*StepState
	byKey map[string]*StepState
	dirty map[string]struct{}
}

type StepState struct {
	ID             uuid.UUID
	Key            string
	Sequence       int
	Type           domain.StepType
	Name           string
	Status         domain.StepStatus
	Input          json.RawMessage
	Output         json.RawMessage
	Error          *ErrorInfo
	Attempt        int
	IdempotencyKey string
	CreatedAt      time.Time
	StartedAt      *time.Time
	CompletedAt    *time.Time
}

func NewRunState(runID uuid.UUID) *RunState {
	return &RunState{RunID: runID, byKey: map[string]*StepState{}, dirty: map[string]struct{}{}}
}

// Reduce folds a full journal into a RunState.
func Reduce(runID uuid.UUID, evs []Event) (*RunState, error) {
	s := NewRunState(runID)
	for _, e := range evs {
		if err := s.Apply(e); err != nil {
			return nil, err
		}
	}
	s.ClearDirty()
	return s, nil
}

func (s *RunState) Step(key string) (*StepState, bool) {
	st, ok := s.byKey[key]
	return st, ok
}

func (s *RunState) StepsCompleted() int {
	n := 0
	for _, st := range s.Steps {
		if st.Status == domain.StepCompleted {
			n++
		}
	}
	return n
}

// DirtySteps returns steps touched since the last ClearDirty, in sequence order.
func (s *RunState) DirtySteps() []*StepState {
	var out []*StepState
	for _, st := range s.Steps {
		if _, ok := s.dirty[st.Key]; ok {
			out = append(out, st)
		}
	}
	return out
}

func (s *RunState) ClearDirty() { s.dirty = map[string]struct{}{} }

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidEvent, fmt.Sprintf(format, args...))
}

func decode[T any](e Event) (T, error) {
	var v T
	if err := json.Unmarshal(e.Payload, &v); err != nil {
		return v, invalid("%s payload: %v", e.Type, err)
	}
	return v, nil
}

func (s *RunState) setRun(to domain.RunStatus) error {
	if !s.Status.CanTransitionTo(to) {
		return fmt.Errorf("%w: %w", ErrInvalidEvent,
			&domain.TransitionError{Entity: "run", From: string(s.Status), To: string(to)})
	}
	s.Status = to
	return nil
}

func (s *RunState) setStep(st *StepState, to domain.StepStatus) error {
	if !st.Status.CanTransitionTo(to) {
		return fmt.Errorf("%w: step %s: %w", ErrInvalidEvent, st.Key,
			&domain.TransitionError{Entity: "step", From: string(st.Status), To: string(to)})
	}
	st.Status = to
	s.dirty[st.Key] = struct{}{}
	return nil
}

func (s *RunState) stepFor(e Event, key string) (*StepState, error) {
	if s.Status != domain.RunRunning {
		return nil, invalid("%s while run is %s", e.Type, s.Status)
	}
	st, ok := s.byKey[key]
	if !ok {
		return nil, invalid("%s for unknown step %q", e.Type, key)
	}
	return st, nil
}

func tp(t time.Time) *time.Time { return &t }

// Apply validates e against the current state and folds it in.
// On error the state is left unchanged except for possibly the event's own step.
func (s *RunState) Apply(e Event) error {
	if e.Sequence != s.LastSequence+1 {
		return invalid("sequence %d, expected %d", e.Sequence, s.LastSequence+1)
	}
	if s.Status == "" && e.Type != RunCreated {
		return invalid("first event must be %s, got %s", RunCreated, e.Type)
	}
	if s.Status.Terminal() {
		return invalid("%s after terminal status %s", e.Type, s.Status)
	}
	at := e.CreatedAt

	switch e.Type {
	case RunCreated:
		if s.Status != "" {
			return invalid("duplicate %s", RunCreated)
		}
		p, err := decode[RunCreatedPayload](e)
		if err != nil {
			return err
		}
		s.Status = domain.RunPending
		s.AgentID, s.AgentVersion, s.Input, s.Limits = p.AgentID, p.AgentVersion, p.Input, p.Limits
		s.CreatedAt = at

	case RunStarted:
		if err := s.setRun(domain.RunRunning); err != nil {
			return err
		}
		if s.StartedAt == nil {
			s.StartedAt = tp(at)
		}

	case RunWaiting:
		p, err := decode[ReasonPayload](e)
		if err != nil {
			return err
		}
		if err := s.setRun(domain.RunWaiting); err != nil {
			return err
		}
		s.SuspendReason, s.WaitUntil = p.Reason, p.Until

	case RunSuspended:
		p, err := decode[ReasonPayload](e)
		if err != nil {
			return err
		}
		if err := s.setRun(domain.RunSuspended); err != nil {
			return err
		}
		s.SuspendReason, s.WaitUntil = p.Reason, nil

	case RunResumed:
		if s.Status != domain.RunWaiting && s.Status != domain.RunSuspended {
			return invalid("%s while run is %s", e.Type, s.Status)
		}
		if err := s.setRun(domain.RunPending); err != nil {
			return err
		}
		s.SuspendReason, s.WaitUntil = "", nil

	case RunRecovered:
		if s.Status != domain.RunRunning {
			return invalid("%s while run is %s", e.Type, s.Status)
		}
		if err := s.setRun(domain.RunPending); err != nil {
			return err
		}

	case RunCompleted:
		p, err := decode[RunCompletedPayload](e)
		if err != nil {
			return err
		}
		for _, st := range s.Steps {
			if !st.Status.Terminal() {
				return invalid("run completed with step %q in %s", st.Key, st.Status)
			}
		}
		if err := s.setRun(domain.RunCompleted); err != nil {
			return err
		}
		s.Output, s.CompletedAt = p.Output, tp(at)

	case RunFailed:
		p, err := decode[RunFailedPayload](e)
		if err != nil {
			return err
		}
		if err := s.setRun(domain.RunFailed); err != nil {
			return err
		}
		s.Error, s.CompletedAt = &p.Error, tp(at)
		s.cancelOpenSteps(at)

	case RunCancelRequested:
		s.CancelRequested = true

	case RunCancelled:
		if err := s.setRun(domain.RunCancelled); err != nil {
			return err
		}
		s.CompletedAt = tp(at)
		s.cancelOpenSteps(at)

	case StepScheduled:
		p, err := decode[StepScheduledPayload](e)
		if err != nil {
			return err
		}
		if s.Status != domain.RunRunning {
			return invalid("%s while run is %s", e.Type, s.Status)
		}
		if p.StepKey == "" || p.IdempotencyKey == "" || p.StepID == uuid.Nil {
			return invalid("%s requires step_key, step_id and idempotency_key", e.Type)
		}
		if !p.StepType.Valid() {
			return invalid("unknown step type %q", p.StepType)
		}
		if _, dup := s.byKey[p.StepKey]; dup {
			return invalid("step %q already scheduled", p.StepKey)
		}
		st := &StepState{
			ID: p.StepID, Key: p.StepKey, Sequence: len(s.Steps) + 1, Type: p.StepType,
			Name: p.Name, Status: domain.StepReady, Input: p.Input,
			IdempotencyKey: p.IdempotencyKey, CreatedAt: at,
		}
		s.Steps = append(s.Steps, st)
		s.byKey[st.Key] = st
		s.dirty[st.Key] = struct{}{}

	case StepStarted:
		p, err := decode[StepRefPayload](e)
		if err != nil {
			return err
		}
		st, err := s.stepFor(e, p.StepKey)
		if err != nil {
			return err
		}
		if err := s.setStep(st, domain.StepRunning); err != nil {
			return err
		}
		st.Attempt++
		st.StartedAt, st.Error = tp(at), nil

	case StepCompleted:
		p, err := decode[StepCompletedPayload](e)
		if err != nil {
			return err
		}
		st, err := s.stepFor(e, p.StepKey)
		if err != nil {
			return err
		}
		if err := s.setStep(st, domain.StepCompleted); err != nil {
			return err
		}
		st.Output, st.Error, st.CompletedAt = p.Output, nil, tp(at)
		if p.Usage != nil {
			s.CostUSD += p.Usage.CostUSD
		}

	case StepFailed:
		p, err := decode[StepFailedPayload](e)
		if err != nil {
			return err
		}
		st, err := s.stepFor(e, p.StepKey)
		if err != nil {
			return err
		}
		if err := s.setStep(st, domain.StepFailed); err != nil {
			return err
		}
		st.Error, st.CompletedAt = &p.Error, tp(at)

	case StepRetryScheduled:
		p, err := decode[StepRetryScheduledPayload](e)
		if err != nil {
			return err
		}
		st, err := s.stepFor(e, p.StepKey)
		if err != nil {
			return err
		}
		if err := s.setStep(st, domain.StepRetrying); err != nil {
			return err
		}
		st.Error = &p.Error

	case StepUnknown:
		p, err := decode[StepRefPayload](e)
		if err != nil {
			return err
		}
		st, err := s.stepFor(e, p.StepKey)
		if err != nil {
			return err
		}
		if err := s.setStep(st, domain.StepUnknown); err != nil {
			return err
		}

	case StepRequeued:
		p, err := decode[StepRefPayload](e)
		if err != nil {
			return err
		}
		st, err := s.stepFor(e, p.StepKey)
		if err != nil {
			return err
		}
		if err := s.setStep(st, domain.StepReady); err != nil {
			return err
		}

	default:
		return invalid("unknown event type %q", e.Type)
	}

	s.LastSequence = e.Sequence
	return nil
}

func (s *RunState) cancelOpenSteps(at time.Time) {
	for _, st := range s.Steps {
		if !st.Status.Terminal() {
			st.Status = domain.StepCancelled
			st.CompletedAt = tp(at)
			s.dirty[st.Key] = struct{}{}
		}
	}
}
