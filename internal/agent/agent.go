// Package agent defines how the engine asks an agent what to do next and how
// it runs one step. Implementations decide; the engine controls execution.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/retry"
)

type ActionKind int

const (
	ActionStep ActionKind = iota + 1
	ActionComplete
	ActionFail
	// ActionAwaitMessage: a conversation replied (Reply) and waits for the
	// next message. No process holds the run meanwhile.
	ActionAwaitMessage
)

type StepSpec struct {
	Key   string
	Type  domain.StepType
	Name  string
	Input json.RawMessage
}

// Action is the agent's decision given the run state so far.
type Action struct {
	Kind ActionKind
	Step StepSpec // ActionStep
	// More are the other tool calls of the same reply, after Step, in order.
	// The engine schedules them with it when the run allows parallel calls.
	More   []StepSpec
	Output json.RawMessage             // ActionComplete
	Error  *events.ErrorInfo           // ActionFail
	Reply  *events.AgentRepliedPayload // ActionAwaitMessage
}

// StepPolicy tells the engine how to retry and recover a step.
type StepPolicy struct {
	Retry retry.Policy
	// RateLimitWait, when positive, is how long to keep retrying while the
	// model provider is rate limited or overloaded (events.IsThrottle),
	// backing off as RateLimitRetry says; Retry's attempts don't count those.
	RateLimitWait  time.Duration
	RateLimitRetry retry.Policy
	// Idempotent steps may be repeated after an ambiguous failure or a crash.
	Idempotent bool
	// RequiresApproval suspends the run before the step until a human decides.
	RequiresApproval bool
	// Immediate steps return from RunStep at once, with no I/O (a task to
	// dispatch, a sleep): the engine runs them in line, the others in parallel.
	Immediate bool
}

// Deferred is returned by RunStep when the step runs outside the engine: the
// engine dispatches it as a task to tool workers and parks the run.
type Deferred struct {
	Queue string
	Tool  string
	Input json.RawMessage
}

func (d *Deferred) Error() string { return "step deferred to queue " + d.Queue }

// Sleep is returned by RunStep to complete the step with Output and park the
// run until Until. No process holds the run while it sleeps.
// Sleep asks the engine to park the run for For. The engine turns it into
// a deadline on the database clock, which every process shares.
type Sleep struct {
	For time.Duration
}

func (s *Sleep) Error() string { return "sleep for " + s.For.String() }

type deltaKey struct{}

// WithDeltas asks the model call that RunStep makes under ctx to stream: write
// receives the reply's text as it is written. It does not change the step's
// result.
func WithDeltas(ctx context.Context, write func(text string)) context.Context {
	return context.WithValue(ctx, deltaKey{}, write)
}

// Agent must be a pure function of the persisted state in Next: after a
// crash, the same state must lead to the same decision.
type Agent interface {
	Next(state *events.RunState) (Action, error)
	// RunStep may be called concurrently for different tool steps.
	RunStep(ctx context.Context, state *events.RunState, step *events.StepState) (json.RawMessage, *events.Usage, error)
	Policy(step *events.StepState) StepPolicy
}

// StepError is a step failure the agent classified.
type StepError struct {
	Info       events.ErrorInfo
	Retryable  bool          // transient: retry within the policy
	Ambiguous  bool          // may have taken effect; retry only if idempotent
	RetryAfter time.Duration // server-provided floor for the next attempt
	FailRun    bool          // when not retried, fail the whole run (otherwise the agent sees the failed step)
}

func (e *StepError) Error() string { return e.Info.Code + ": " + e.Info.Message }

type Factory func(config json.RawMessage) (Agent, error)

// Registry maps a model provider prefix ("anthropic" in "anthropic:claude-opus-5-5") to a factory.
type Registry map[string]Factory

func (r Registry) Build(config json.RawMessage) (Agent, error) {
	var cfg struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(config, &cfg); err != nil {
		return nil, fmt.Errorf("agent config: %w", err)
	}
	provider, _, _ := strings.Cut(cfg.Model, ":")
	f, ok := r[provider]
	if !ok {
		return nil, fmt.Errorf("no agent provider for model %q", cfg.Model)
	}
	return f(config)
}
