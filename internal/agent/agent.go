// Package agent defines how the engine asks an agent what to do next and how
// it runs one step. Implementations decide; the engine controls execution.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

type ActionKind int

const (
	ActionStep ActionKind = iota + 1
	ActionComplete
	ActionFail
)

type StepSpec struct {
	Key   string
	Type  domain.StepType
	Name  string
	Input json.RawMessage
}

// Action is the agent's decision given the run state so far.
type Action struct {
	Kind   ActionKind
	Step   StepSpec          // ActionStep
	Output json.RawMessage   // ActionComplete
	Error  *events.ErrorInfo // ActionFail
}

// Agent must be a pure function of the persisted state in Next: after a
// crash, the same state must lead to the same decision.
type Agent interface {
	Next(state *events.RunState) (Action, error)
	RunStep(ctx context.Context, state *events.RunState, step *events.StepState) (json.RawMessage, *events.Usage, error)
}

// StepError is a step failure the agent classified.
type StepError struct {
	Info events.ErrorInfo
}

func (e *StepError) Error() string { return e.Info.Code + ": " + e.Info.Message }

type Factory func(config json.RawMessage) (Agent, error)

// Registry maps a model provider prefix ("fake" in "fake:echo") to a factory.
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

func DefaultRegistry() Registry {
	return Registry{"fake": NewFake}
}
