package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/llm"
	"github.com/ErnandesCavalheiro/sinuelo/internal/retry"
	"github.com/ErnandesCavalheiro/sinuelo/internal/tools"
)

// ToolConfig declares a tool the model may call and how the runtime runs it.
// maxSleepSeconds caps the built-in sleep tool (30 days).
const maxSleepSeconds = 30 * 24 * 3600

type ToolConfig struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	Executor    tools.Executor  `json:"executor"`
	Idempotent  bool            `json:"idempotent"` // default false: never blindly retried (D5)
	Retry       *retry.Policy   `json:"retry,omitempty"`
	// RequiresApproval makes a human approve each call before it runs.
	RequiresApproval bool `json:"requires_approval,omitempty"`
}

// LLMConfig is the configuration of a model-driven agent:
//
//	{"model": "anthropic:claude-opus-5-5", "instructions": "...", "effort": "medium",
//	 "max_tokens": 16000, "tools": [...], "retry": {...}, "pricing": {...}}
type LLMConfig struct {
	Model        string        `json:"model"`
	Instructions string        `json:"instructions"`
	MaxTokens    int           `json:"max_tokens"`
	Effort       string        `json:"effort"`
	Tools        []ToolConfig  `json:"tools"`
	Retry        *retry.Policy `json:"retry,omitempty"`
	Pricing      *llm.Price    `json:"pricing,omitempty"`
	// RateLimitMaxWaitSeconds is how long a model call keeps being retried
	// while the provider is rate limited or overloaded. Unset, it is
	// DefaultRateLimitWait, unless Retry is set; 0 makes those errors count
	// against Retry's attempts like any other.
	RateLimitMaxWaitSeconds *int `json:"rate_limit_max_wait_seconds,omitempty"`
	// Script holds the replies of a "script:<name>" model (see llm.Script).
	Script []llm.ScriptReply `json:"script,omitempty"`
	// Conversation keeps the run open after each reply, waiting for the
	// next message (POST /v1/runs/{id}/messages) until it is ended.
	Conversation bool `json:"conversation,omitempty"`
	// MaxParallelTools is how many tool calls of one run may be in progress
	// at once; 0 means events.DefaultMaxParallelTools, and 1 runs the calls
	// of a reply one at a time, in order.
	MaxParallelTools int `json:"max_parallel_tools,omitempty"`
}

// DefaultRateLimitWait outlasts provider incidents and per-minute or hourly
// limits, while a run with no hope still ends the same day.
const DefaultRateLimitWait = time.Hour

// rateLimit is the model call's policy for a throttled provider. Waits are
// capped at no less than a sixtieth of the budget, so that one call journals
// some 60 to 70 attempts at most.
func (c LLMConfig) rateLimit() (wait time.Duration, backoff retry.Policy) {
	switch {
	case c.RateLimitMaxWaitSeconds != nil:
		wait = time.Duration(*c.RateLimitMaxWaitSeconds) * time.Second
	case c.Retry == nil:
		wait = DefaultRateLimitWait
	}
	backoff = retry.Default()
	backoff.MaxInterval = time.Minute
	if c.Retry != nil {
		backoff = c.Retry.Normalize()
		backoff.InitialIntervalMS, backoff.MaxIntervalMS = 0, 0 // already applied
	}
	backoff.Multiplier = 2
	backoff.MaxInterval = max(backoff.MaxInterval, wait/60)
	return wait, backoff
}

var toolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func ParseLLMConfig(raw json.RawMessage) (LLMConfig, error) {
	var c LLMConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("agent config: %w", err)
	}
	provider, model, ok := strings.Cut(c.Model, ":")
	if !ok || provider == "" || model == "" {
		return c, fmt.Errorf(`model must be "provider:model", got %q`, c.Model)
	}
	if provider == "script" && len(c.Script) == 0 {
		return c, fmt.Errorf(`model %q needs a "script": a list of replies like {"text": "...", "tool_calls": [{"name": "...", "input": {...}}]}`, c.Model)
	}
	if w := c.RateLimitMaxWaitSeconds; w != nil && (*w < 0 || *w > 7*24*3600) {
		return c, fmt.Errorf("rate_limit_max_wait_seconds must be between 0 and 604800 (7 days); 0 counts rate limits against retry.max_attempts")
	}
	if c.MaxParallelTools < 0 || c.MaxParallelTools > 100 {
		return c, fmt.Errorf("max_parallel_tools must be between 1 and 100 (1 runs tool calls one at a time, in order)")
	}
	switch c.Effort {
	case "", "low", "medium", "high", "xhigh", "max":
	default:
		return c, fmt.Errorf("unknown effort %q", c.Effort)
	}
	seen := map[string]bool{}
	for i, t := range c.Tools {
		if !toolName.MatchString(t.Name) {
			return c, fmt.Errorf("invalid tool name %q", t.Name)
		}
		if seen[t.Name] {
			hint := ""
			if t.Executor.Type == "mcp" {
				hint = " (if two MCP servers use this name, give one a prefix)"
			}
			return c, fmt.Errorf("duplicate tool %q%s", t.Name, hint)
		}
		seen[t.Name] = true
		if t.Executor.Type == "sleep" {
			if len(t.InputSchema) == 0 {
				t.InputSchema = json.RawMessage(`{"type":"object","properties":{"seconds":{"type":"number","description":"How long to wait, in seconds"}},"required":["seconds"]}`)
			}
			if t.Description == "" {
				t.Description = "Pause this task for the given number of seconds, then continue."
			}
			c.Tools[i] = t
		}
		var schema map[string]any
		if json.Unmarshal(t.InputSchema, &schema) != nil || schema["type"] != "object" {
			return c, fmt.Errorf("tool %s: input_schema must be a JSON Schema object with type \"object\"", t.Name)
		}
		switch t.Executor.Type {
		case "http", "mcp":
			if !strings.HasPrefix(t.Executor.URL, "http") {
				return c, fmt.Errorf("tool %s: %s executor needs a url", t.Name, t.Executor.Type)
			}
		case "worker":
		case "sleep":
		default:
			return c, fmt.Errorf("tool %s: executor type must be \"http\", \"mcp\", \"worker\" or \"sleep\"", t.Name)
		}
	}
	return c, nil
}

// ValidateConfig checks an agent configuration at registration time.
func ValidateConfig(raw json.RawMessage) error {
	var head struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return err
	}
	if strings.HasPrefix(head.Model, "fake:") {
		_, err := NewFake(raw)
		return err
	}
	_, err := ParseLLMConfig(raw)
	return err
}

// LLMAgent runs the standard loop: model call, then each requested tool call
// as its own step, then the next model call with the results, until the model
// answers without tool calls.
type LLMAgent struct {
	cfg      LLMConfig
	model    string
	provider llm.Provider
	tools    map[string]ToolConfig
	policy   *tools.Policy // limits on HTTP tools; nil grants nothing extra
	// decoded caches the replies of finished model steps. Every model call
	// needs all of them again, and a step's output never changes. Only Next
	// and model steps use it, on the execution's goroutine; tool steps, which
	// run concurrently, only read the agent.
	decoded map[uuid.UUID]llm.Response
}

func LLMFactory(p llm.Provider) Factory {
	return func(raw json.RawMessage) (Agent, error) {
		cfg, err := ParseLLMConfig(raw)
		if err != nil {
			return nil, err
		}
		_, model, _ := strings.Cut(cfg.Model, ":")
		a := &LLMAgent{cfg: cfg, model: model, provider: p, tools: map[string]ToolConfig{}}
		for _, t := range cfg.Tools {
			a.tools[t.Name] = t
		}
		return a, nil
	}
}

// Registry with the fake agent and one LLM agent per provider.
func NewRegistry(providers ...llm.Provider) Registry {
	r := Registry{"fake": NewFake, "script": scriptFactory}
	for _, p := range providers {
		r[p.Name()] = LLMFactory(p)
	}
	return r
}

// WithToolPolicy returns a registry whose agents call HTTP tools under p, the
// operator's policy. It is applied when a step runs, not when an agent is
// registered.
func (r Registry) WithToolPolicy(p *tools.Policy) Registry {
	out := Registry{}
	for name, factory := range r {
		out[name] = func(raw json.RawMessage) (Agent, error) {
			a, err := factory(raw)
			if l, ok := a.(*LLMAgent); ok && l != nil {
				l.policy = p
			}
			return a, err
		}
	}
	return out
}

// scriptFactory builds an LLM agent whose model is the script in its own
// configuration: the full agent loop, with no provider behind it.
func scriptFactory(raw json.RawMessage) (Agent, error) {
	cfg, err := ParseLLMConfig(raw)
	if err != nil {
		return nil, err
	}
	return LLMFactory(&llm.Script{Replies: cfg.Script})(raw)
}

type toolStepInput struct {
	CallID string          `json:"call_id"`
	Tool   string          `json:"tool"`
	Input  json.RawMessage `json:"input"`
}

func llmSteps(s *events.RunState) []*events.StepState {
	var out []*events.StepState
	for _, st := range s.Steps {
		if st.Type == domain.StepLLMCall {
			out = append(out, st)
		}
	}
	return out
}

func toolKey(llmIndex int, callID string) string { return fmt.Sprintf("tool:%d:%s", llmIndex, callID) }

// response decodes a completed model step's output. The result is shared:
// don't change it.
func (a *LLMAgent) response(st *events.StepState) (llm.Response, error) {
	if r, ok := a.decoded[st.ID]; ok {
		return r, nil
	}
	var r llm.Response
	if err := json.Unmarshal(st.Output, &r); err != nil {
		return r, err
	}
	if st.Status == domain.StepCompleted {
		if a.decoded == nil {
			a.decoded = map[uuid.UUID]llm.Response{}
		}
		a.decoded[st.ID] = r
	}
	return r, nil
}

func (a *LLMAgent) Next(state *events.RunState) (Action, error) {
	calls := llmSteps(state)
	if len(calls) == 0 {
		return Action{Kind: ActionStep, Step: StepSpec{Key: "llm:1", Type: domain.StepLLMCall, Name: a.model}}, nil
	}
	n := len(calls)
	last := calls[n-1]
	if last.Status == domain.StepFailed {
		return Action{Kind: ActionFail, Error: last.Error}, nil
	}
	if last.Status != domain.StepCompleted {
		return Action{}, fmt.Errorf("llm step %s is %s", last.Key, last.Status)
	}
	resp, err := a.response(last)
	if err != nil {
		return Action{}, fmt.Errorf("decode %s output: %w", last.Key, err)
	}
	var missing []StepSpec
	seen := map[string]bool{}
	for _, call := range resp.ToolCalls {
		key := toolKey(n, call.ID)
		st, ok := state.Step(key)
		switch {
		case seen[key]:
		case !ok:
			in, _ := json.Marshal(toolStepInput{CallID: call.ID, Tool: call.Name, Input: call.Input})
			missing = append(missing, StepSpec{Key: key, Type: domain.StepToolCall, Name: call.Name, Input: in})
		case !st.Status.Terminal():
			return Action{}, fmt.Errorf("tool step %s is %s", key, st.Status)
		}
		seen[key] = true
	}
	if len(missing) > 0 {
		return Action{Kind: ActionStep, Step: missing[0], More: missing[1:]}, nil
	}
	if len(resp.ToolCalls) > 0 {
		return Action{Kind: ActionStep, Step: StepSpec{Key: fmt.Sprintf("llm:%d", n+1), Type: domain.StepLLMCall, Name: a.model}}, nil
	}
	if a.cfg.Conversation {
		if messagesAfter(state, n) != "" {
			return Action{Kind: ActionStep, Step: StepSpec{Key: fmt.Sprintf("llm:%d", n+1), Type: domain.StepLLMCall, Name: a.model}}, nil
		}
		if !state.ConversationEnded {
			return Action{Kind: ActionAwaitMessage, Reply: &events.AgentRepliedPayload{StepKey: last.Key, Text: resp.Text}}, nil
		}
	}
	out, _ := json.Marshal(map[string]any{"text": resp.Text, "stop_reason": resp.StopReason})
	return Action{Kind: ActionComplete, Output: out}, nil
}

func (a *LLMAgent) Policy(step *events.StepState) StepPolicy {
	if step.Type == domain.StepToolCall {
		if t, ok := a.tools[step.Name]; ok {
			p := StepPolicy{Retry: retry.Default(), Idempotent: t.Idempotent, RequiresApproval: t.RequiresApproval,
				// HTTP and MCP calls run in this worker, concurrently.
				Immediate: t.Executor.Type != "http" && t.Executor.Type != "mcp"}
			if t.Retry != nil {
				p.Retry = *t.Retry
			}
			return p
		}
		return StepPolicy{Retry: retry.Default(), Immediate: true} // unknown tool
	}
	p := StepPolicy{Retry: retry.Default(), Idempotent: true} // model calls have no external side effects
	if a.cfg.Retry != nil {
		p.Retry = *a.cfg.Retry
	}
	p.RateLimitWait, p.RateLimitRetry = a.cfg.rateLimit()
	return p
}

func (a *LLMAgent) RunStep(ctx context.Context, state *events.RunState, step *events.StepState) (json.RawMessage, *events.Usage, error) {
	if step.Type == domain.StepToolCall {
		return a.runTool(ctx, state, step)
	}
	return a.runModel(ctx, state, step)
}

// conversation rebuilds the model conversation from the journal, up to (not
// including) the LLM step `upTo`.
func (a *LLMAgent) conversation(state *events.RunState, upTo *events.StepState) ([]llm.Turn, error) {
	turns := []llm.Turn{{Role: llm.TurnUser, Text: userText(state.Input)}}
	for i, st := range llmSteps(state) {
		if st.Key == upTo.Key {
			break
		}
		resp, err := a.response(st)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", st.Key, err)
		}
		turns = append(turns, llm.Turn{Role: llm.TurnAssistant, Native: resp.Native})
		if len(resp.ToolCalls) == 0 {
			// In a conversation, the user's next message follows the reply.
			if text := messagesAfter(state, i+1); text != "" {
				turns = append(turns, llm.Turn{Role: llm.TurnUser, Text: text})
			}
			continue
		}
		results := make([]llm.ToolResult, 0, len(resp.ToolCalls))
		for _, call := range resp.ToolCalls {
			ts, ok := state.Step(toolKey(i+1, call.ID))
			switch {
			case !ok:
				return nil, fmt.Errorf("missing tool step for call %s", call.ID)
			case ts.Status == domain.StepCompleted:
				results = append(results, llm.ToolResult{CallID: call.ID, Content: string(ts.Output)})
			default:
				msg := "tool call did not complete"
				if ts.Error != nil {
					msg = ts.Error.Message
				}
				results = append(results, llm.ToolResult{CallID: call.ID, Content: msg, IsError: true})
			}
		}
		turns = append(turns, llm.Turn{Role: llm.TurnToolResults, Results: results})
	}
	return turns, nil
}

// messagesAfter joins the messages that arrived after the reply of the
// n-th model call (normally one; several are sent as one turn).
func messagesAfter(state *events.RunState, n int) string {
	var parts []string
	for _, m := range state.Messages {
		if m.AfterLLM == n {
			parts = append(parts, m.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func userText(input json.RawMessage) string {
	var in struct {
		Message *string `json:"message"`
	}
	if json.Unmarshal(input, &in) == nil && in.Message != nil {
		return *in.Message
	}
	return string(input)
}

func (a *LLMAgent) runModel(ctx context.Context, state *events.RunState, step *events.StepState) (json.RawMessage, *events.Usage, error) {
	turns, err := a.conversation(state, step)
	if err != nil {
		return nil, nil, &StepError{Info: events.ErrorInfo{Code: "corrupt_conversation", Message: err.Error()}, FailRun: true}
	}
	defs := make([]llm.ToolDef, 0, len(a.cfg.Tools))
	for _, t := range a.cfg.Tools {
		defs = append(defs, llm.ToolDef{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	onDelta, _ := ctx.Value(deltaKey{}).(func(string))
	resp, err := a.provider.Complete(ctx, llm.Request{
		Model: a.model, System: a.cfg.Instructions, Tools: defs, Turns: turns,
		MaxTokens: a.cfg.MaxTokens, Effort: a.cfg.Effort,
		SingleCall: len(a.cfg.Tools) == 0 && !a.cfg.Conversation,
		OnDelta:    onDelta,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		var le *llm.Error
		if errors.As(err, &le) {
			return nil, nil, &StepError{
				Info:      events.ErrorInfo{Code: le.Code, Message: le.Error(), Retryable: le.Retryable},
				Retryable: le.Retryable, RetryAfter: le.RetryAfter, FailRun: true,
			}
		}
		return nil, nil, &StepError{Info: events.ErrorInfo{Code: "llm_error", Message: err.Error()}, FailRun: true}
	}
	if a.cfg.Pricing != nil {
		resp.Usage.CostUSD = a.cfg.Pricing.Cost(resp.Usage)
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return nil, nil, err
	}
	return out, &resp.Usage, nil
}

func (a *LLMAgent) runTool(ctx context.Context, state *events.RunState, step *events.StepState) (json.RawMessage, *events.Usage, error) {
	var in toolStepInput
	if err := json.Unmarshal(step.Input, &in); err != nil {
		return nil, nil, &StepError{Info: events.ErrorInfo{Code: "bad_tool_input", Message: err.Error()}}
	}
	t, ok := a.tools[in.Tool]
	if !ok {
		// Reported back to the model as a failed tool call.
		return nil, nil, &StepError{Info: events.ErrorInfo{Code: "unknown_tool", Message: fmt.Sprintf("tool %q is not available", in.Tool)}}
	}
	if t.Executor.Type == "sleep" {
		var in2 struct {
			Seconds float64 `json:"seconds"`
		}
		if err := json.Unmarshal(in.Input, &in2); err != nil || in2.Seconds < 0 || in2.Seconds > maxSleepSeconds {
			return nil, nil, &StepError{Info: events.ErrorInfo{Code: "bad_tool_input",
				Message: fmt.Sprintf("seconds must be a number between 0 and %d", maxSleepSeconds)}}
		}
		return nil, nil, &Sleep{For: time.Duration(in2.Seconds * float64(time.Second))}
	}
	if t.Executor.Type == "worker" {
		queue := t.Executor.Queue
		if queue == "" {
			queue = "default"
		}
		return nil, nil, &Deferred{Queue: queue, Tool: in.Tool, Input: in.Input}
	}
	out, err := t.Executor.Execute(ctx, a.policy, tools.Call{
		RunID: state.RunID.String(), StepKey: step.Key, IdempotencyKey: step.IdempotencyKey,
		Tool: in.Tool, Input: in.Input, Schema: t.InputSchema,
	})
	if err == nil {
		return out, nil, nil
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	var te *tools.Error
	if !errors.As(err, &te) {
		return nil, nil, &StepError{Info: events.ErrorInfo{Code: "tool_error", Message: err.Error()}, Retryable: true, Ambiguous: true}
	}
	se := &StepError{Info: events.ErrorInfo{Message: te.Message}, RetryAfter: te.RetryAfter}
	switch te.Kind {
	case tools.Permanent:
		se.Info.Code = "tool_rejected"
	case tools.NotProcessed:
		se.Info.Code, se.Retryable = "tool_unavailable", true
	case tools.Ambiguous:
		se.Info.Code, se.Retryable, se.Ambiguous = "tool_outcome_unknown", true, true
	}
	se.Info.Retryable = se.Retryable
	return nil, nil, se
}
