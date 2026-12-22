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

// maxFakeOutput bounds output_bytes: a tenant's configuration must not make a
// worker allocate without limit.
const maxFakeOutput = 1 << 20

// Fake is a deterministic agent for tests and demos. Config:
//
//	{"model": "fake:echo", "fake": {"steps": 3, "step_delay_ms": 100, "fail_at_step": 0, "output_bytes": 0}}
//
// It runs `steps` LLM_CALL steps, each sleeping step_delay_ms, then completes
// echoing the input message. fail_at_step > 0 makes that step fail permanently.
// output_bytes > 0 pads each step's output to about that size, so benchmarks
// can measure how journal size affects the runtime.
type Fake struct {
	Steps      int
	StepDelay  time.Duration
	FailAtStep int
	Pad        string
}

func NewFake(config json.RawMessage) (Agent, error) {
	var cfg struct {
		Fake struct {
			Steps       *int `json:"steps"`
			StepDelayMS int  `json:"step_delay_ms"`
			FailAtStep  int  `json:"fail_at_step"`
			OutputBytes int  `json:"output_bytes"`
		} `json:"fake"`
	}
	if err := json.Unmarshal(config, &cfg); err != nil {
		return nil, err
	}
	f := &Fake{Steps: 2, StepDelay: time.Duration(cfg.Fake.StepDelayMS) * time.Millisecond, FailAtStep: cfg.Fake.FailAtStep}
	if n := cfg.Fake.OutputBytes; n > 0 {
		f.Pad = strings.Repeat("x", min(n, maxFakeOutput))
	}
	if cfg.Fake.Steps != nil {
		f.Steps = *cfg.Fake.Steps
	}
	return f, nil
}

func (f *Fake) Next(state *events.RunState) (Action, error) {
	n := len(state.Steps)
	if n < f.Steps {
		key := fmt.Sprintf("llm:%d", n+1)
		input, _ := json.Marshal(map[string]int{"step": n + 1})
		return Action{Kind: ActionStep, Step: StepSpec{Key: key, Type: domain.StepLLMCall, Name: "fake.llm", Input: input}}, nil
	}
	var in struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(state.Input, &in)
	out, _ := json.Marshal(map[string]any{"echo": in.Message, "steps": n})
	return Action{Kind: ActionComplete, Output: out}, nil
}

func (f *Fake) RunStep(ctx context.Context, _ *events.RunState, step *events.StepState) (json.RawMessage, *events.Usage, error) {
	if f.StepDelay > 0 {
		t := time.NewTimer(f.StepDelay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-t.C:
		}
	}
	if step.Sequence == f.FailAtStep {
		return nil, nil, &StepError{Info: events.ErrorInfo{Code: "fake_failure", Message: "configured to fail"}, FailRun: true}
	}
	res := map[string]any{"step": step.Sequence, "attempt": step.Attempt}
	if f.Pad != "" {
		res["pad"] = f.Pad
	}
	out, _ := json.Marshal(res)
	return out, &events.Usage{Provider: "fake", Model: "echo", InputTokens: 10, OutputTokens: 5, CostUSD: 0.001}, nil
}

func (f *Fake) Policy(*events.StepState) StepPolicy {
	return StepPolicy{Retry: retry.Default(), Idempotent: true}
}
