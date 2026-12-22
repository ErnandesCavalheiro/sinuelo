package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

// ErrInvalidEvent is wrapped by every error Apply returns.
var ErrInvalidEvent = errors.New("invalid event")

// RunState is the projection of a run's journal. It is a pure function of the
// events: Reduce(journal) must always equal what the store persisted.
type RunState struct {
	RunID         uuid.UUID
	Status        domain.RunStatus
	AgentID       uuid.UUID
	AgentVersion  int
	Input         json.RawMessage
	Output        json.RawMessage
	Error         *ErrorInfo
	Limits        Limits
	SuspendReason string
	// Messages sent after the first one (the run's input), in order.
	Messages []Message
	// ConversationEnded: complete after the current reply instead of waiting.
	ConversationEnded bool
	WaitUntil         *time.Time
	CancelRequested   bool
	CostUSD           float64
	LastSequence      int64
	MaxParallelTools  int
	CreatedAt         time.Time
	StartedAt         *time.Time
	CompletedAt       *time.Time

	// LLMCalls counts the LLM_CALL steps, so a message can be placed without
	// scanning every step.
	LLMCalls int

	// WorkerErrors counts the worker errors since the run last made progress:
	// since a step ended, or since a person resumed the run.
	WorkerErrors int

	Steps []*StepState
	byKey map[string]int // index in Steps
	dirty map[string]struct{}
	// gen marks the steps this state may change in place; the others are
	// shared with a clone and are copied first (see mutable).
	gen        uint64
	sharedKeys bool // byKey is shared with a clone
}

// Message is a user message of a conversation. AfterLLM is how many model
// calls had been made when it arrived: it follows that call's reply.
type Message struct {
	Text     string
	From     string
	AfterLLM int
	At       time.Time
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
	Approval       *ApprovalState
	// Dispatched: the step is with tool workers or the clock, not the lease
	// holder. Until is the clock's deadline.
	Dispatched bool
	Until      *time.Time
	RetryAt    *time.Time // when a RETRYING step is due
	// Throttled counts the retries asked for by the provider (IsThrottle),
	// since ThrottledSince: they are limited by time, not by attempts.
	Throttled      int        `json:"-"`
	ThrottledSince *time.Time `json:"-"`
	gen            uint64     // the RunState.gen that may change this step in place
}

type ApprovalState struct {
	ID        uuid.UUID
	Tool      string
	Input     json.RawMessage
	Status    string
	Comment   string
	DecidedBy string
	CreatedAt time.Time
	DecidedAt *time.Time
}

func NewRunState(runID uuid.UUID) *RunState {
	return &RunState{RunID: runID, byKey: map[string]int{}, dirty: map[string]struct{}{}, gen: nextGen()}
}

var generation atomic.Uint64

func nextGen() uint64 { return generation.Add(1) }

// Clone returns a state that can take more events without changing s, and
// without s's later events changing it. Steps are copied only when one of the
// two changes them, so the cost does not depend much on how long the run is.
// The clone starts with no dirty steps. Raw JSON, errors and times are never
// changed in place, so both keep sharing them.
func (s *RunState) Clone() *RunState {
	c := *s
	c.Steps = slices.Clone(s.Steps)
	c.Messages = slices.Clip(s.Messages)
	c.dirty = map[string]struct{}{}
	// Neither side owns the existing steps or the index any more.
	s.gen, c.gen = nextGen(), nextGen()
	s.sharedKeys, c.sharedKeys = true, true
	return &c
}

// mutable returns st, or a copy that replaces it in s if st is shared with a
// clone. Every change to a step goes through here.
func (s *RunState) mutable(st *StepState) *StepState {
	if st.gen == s.gen {
		return st
	}
	cp := *st
	cp.gen = s.gen
	if st.Approval != nil {
		ap := *st.Approval
		cp.Approval = &ap
	}
	s.Steps[cp.Sequence-1] = &cp
	return &cp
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

// Step returns the step with the given key. It is read-only: changes go
// through events.
func (s *RunState) Step(key string) (*StepState, bool) {
	i, ok := s.byKey[key]
	if !ok {
		return nil, false
	}
	return s.Steps[i], true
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
	for key := range s.dirty {
		if st, ok := s.Step(key); ok {
			out = append(out, st)
		}
	}
	slices.SortFunc(out, func(a, b *StepState) int { return a.Sequence - b.Sequence })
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
	// Steps change while the run executes, while it waits on a tool worker,
	// while it is suspended for a person, and while it is queued: with several
	// calls out, one can end after another already resumed the run.
	if s.Status != domain.RunRunning && s.Status != domain.RunWaiting && s.Status != domain.RunSuspended && s.Status != domain.RunPending {
		return nil, invalid("%s while run is %s", e.Type, s.Status)
	}
	st, ok := s.Step(key)
	if !ok {
		return nil, invalid("%s for unknown step %q", e.Type, key)
	}
	return s.mutable(st), nil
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
		s.MaxParallelTools = p.MaxParallelTools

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
		if p.Reason == WorkerError {
			s.WorkerErrors++
		}
		s.dispatchedByReason(p.Reason)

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
		if s.Status == domain.RunSuspended {
			s.WorkerErrors = 0
		}
		if err := s.setRun(domain.RunPending); err != nil {
			return err
		}
		s.SuspendReason, s.WaitUntil = "", nil
		// A person resuming the run grants a new wait for the provider.
		p, err := decode[ReasonPayload](e)
		if err != nil {
			return err
		}
		if p.Reason == "user_resumed" {
			for _, st := range s.Steps {
				if st.ThrottledSince != nil {
					st = s.mutable(st)
					st.Throttled, st.ThrottledSince = 0, nil
				}
			}
		}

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
			gen: s.gen,
			ID:  p.StepID, Key: p.StepKey, Sequence: len(s.Steps) + 1, Type: p.StepType,
			Name: p.Name, Status: domain.StepReady, Input: p.Input,
			IdempotencyKey: p.IdempotencyKey, CreatedAt: at,
		}
		if s.sharedKeys {
			s.byKey, s.sharedKeys = maps.Clone(s.byKey), false
		}
		s.byKey[st.Key] = len(s.Steps)
		s.Steps = append(s.Steps, st)
		if st.Type == domain.StepLLMCall {
			s.LLMCalls++
		}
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
		st.StartedAt, st.Error, st.RetryAt = tp(at), nil, nil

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
		s.WorkerErrors = 0
		st.Dispatched, st.Until = false, nil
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
		s.WorkerErrors = 0
		st.Dispatched, st.Until, st.RetryAt = false, nil, nil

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
		st.Error, st.RetryAt = &p.Error, tp(p.RetryAt)
		if IsThrottle(p.Error.Code) {
			st.Throttled++
			if st.ThrottledSince == nil {
				st.ThrottledSince = tp(at)
			}
		}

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
		st.Dispatched, st.Until = false, nil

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
		st.Dispatched, st.Until, st.RetryAt = false, nil, nil

	case StepDispatched:
		p, err := decode[StepDispatchedPayload](e)
		if err != nil {
			return err
		}
		st, err := s.stepFor(e, p.StepKey)
		if err != nil {
			return err
		}
		if st.Status != domain.StepRunning || st.Dispatched {
			return invalid("%s for step %q in %s", e.Type, p.StepKey, st.Status)
		}
		st.Dispatched, st.Until = true, p.Until

	case ApprovalRequested:
		p, err := decode[ApprovalRequestedPayload](e)
		if err != nil {
			return err
		}
		st, err := s.stepFor(e, p.StepKey)
		if err != nil {
			return err
		}
		if st.Approval != nil {
			return invalid("step %q already has an approval", p.StepKey)
		}
		if st.Status != domain.StepReady {
			return invalid("approval requested for step %q in %s", p.StepKey, st.Status)
		}
		st.Approval = &ApprovalState{ID: p.ApprovalID, Tool: p.Tool, Input: p.Input, Status: ApprovalPending, CreatedAt: at}
		s.dirty[st.Key] = struct{}{}

	case ApprovalDecided:
		p, err := decode[ApprovalDecidedPayload](e)
		if err != nil {
			return err
		}
		st, err := s.stepFor(e, p.StepKey)
		if err != nil {
			return err
		}
		if st.Approval == nil || st.Approval.ID != p.ApprovalID {
			return invalid("unknown approval %s", p.ApprovalID)
		}
		if st.Approval.Status != ApprovalPending {
			return invalid("approval %s already %s", p.ApprovalID, st.Approval.Status)
		}
		if p.Decision != ApprovalApproved && p.Decision != ApprovalRejected {
			return invalid("decision must be %s or %s", ApprovalApproved, ApprovalRejected)
		}
		st.Approval.Status, st.Approval.Comment, st.Approval.DecidedBy, st.Approval.DecidedAt = p.Decision, p.Comment, p.DecidedBy, tp(at)
		s.dirty[st.Key] = struct{}{}

	case RunLimitsUpdated:
		p, err := decode[RunLimitsUpdatedPayload](e)
		if err != nil {
			return err
		}
		if s.Status != domain.RunSuspended {
			return invalid("%s while run is %s", e.Type, s.Status)
		}
		s.Limits = p.Limits

	case AgentReplied:
		p, err := decode[AgentRepliedPayload](e)
		if err != nil {
			return err
		}
		s.Output, _ = json.Marshal(map[string]string{"text": p.Text})

	case MessageReceived:
		p, err := decode[MessageReceivedPayload](e)
		if err != nil {
			return err
		}
		if s.Status != domain.RunWaiting || s.SuspendReason != WaitingForMessage {
			return invalid("%s while run is %s (%s)", e.Type, s.Status, s.SuspendReason)
		}
		if s.ConversationEnded {
			return invalid("%s after the conversation ended", e.Type)
		}
		s.Messages = append(s.Messages, Message{Text: p.Text, From: p.From, AfterLLM: s.LLMCalls, At: at})

	case ConversationEnded:
		s.ConversationEnded = true

	default:
		return invalid("unknown event type %q", e.Type)
	}

	s.LastSequence = e.Sequence
	return nil
}

func (s *RunState) cancelOpenSteps(at time.Time) {
	for _, st := range s.Steps {
		pending := st.Approval != nil && st.Approval.Status == ApprovalPending
		if !pending && st.Status.Terminal() {
			continue
		}
		st = s.mutable(st)
		if pending {
			st.Approval.Status, st.Approval.DecidedAt = ApprovalCancelled, tp(at)
			s.dirty[st.Key] = struct{}{}
		}
		if !st.Status.Terminal() {
			st.Status = domain.StepCancelled
			st.CompletedAt = tp(at)
			s.dirty[st.Key] = struct{}{}
		}
	}
}

// Decode parses an event's payload.
func Decode[T any](e Event) (T, error) { return decode[T](e) }
