package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

// Anthropic calls the Messages API through the official SDK. SDK retries are
// disabled: the runtime owns retries so every attempt is journaled.
type Anthropic struct {
	client anthropic.Client
}

func NewAnthropic(apiKey, baseURL string) *Anthropic {
	opts := []option.RequestOption{option.WithMaxRetries(0), option.WithRequestTimeout(10 * time.Minute)}
	if apiKey != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	return &Anthropic{client: anthropic.NewClient(opts...)}
}

func (a *Anthropic) Name() string { return "anthropic" }

func (a *Anthropic) Complete(ctx context.Context, req Request) (*Response, error) {
	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(req.Model),
		MaxTokens: int64(req.MaxTokens),
	}
	if params.MaxTokens <= 0 {
		params.MaxTokens = 16000
	}
	if req.System != "" {
		params.System = []anthropic.TextBlockParam{{Text: req.System, CacheControl: anthropic.NewCacheControlEphemeralParam()}}
	}
	if req.Effort != "" {
		params.OutputConfig = anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(req.Effort)}
	}
	for _, t := range req.Tools {
		var schema anthropic.ToolInputSchemaParam
		if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
			return nil, &Error{Provider: "anthropic", Code: "invalid_tool_schema", Message: fmt.Sprintf("tool %s: %v", t.Name, err)}
		}
		tool := anthropic.ToolUnionParamOfTool(schema, t.Name)
		if t.Description != "" {
			tool.OfTool.Description = anthropic.String(t.Description)
		}
		params.Tools = append(params.Tools, tool)
	}
	for _, turn := range req.Turns {
		switch turn.Role {
		case TurnUser:
			params.Messages = append(params.Messages, anthropic.NewUserMessage(anthropic.NewTextBlock(turn.Text)))
		case TurnAssistant:
			// Replay the journaled assistant message unchanged (thinking blocks included).
			params.Messages = append(params.Messages, param.Override[anthropic.MessageParam](turn.Native))
		case TurnToolResults:
			blocks := make([]anthropic.ContentBlockParamUnion, 0, len(turn.Results))
			for _, r := range turn.Results {
				blocks = append(blocks, anthropic.NewToolResultBlock(r.CallID, r.Content, r.IsError))
			}
			params.Messages = append(params.Messages, anthropic.NewUserMessage(blocks...))
		}
	}
	if !req.SingleCall {
		cacheHistory(params.Messages)
	}

	start := time.Now()
	msg, err := a.client.Messages.New(ctx, params)
	if err != nil {
		return nil, classifyAnthropic(err)
	}
	if msg.StopReason == anthropic.StopReasonRefusal {
		return nil, &Error{Provider: "anthropic", Code: "refusal", Message: string(msg.StopDetails.Category) + ": " + msg.StopDetails.Explanation}
	}

	native, err := json.Marshal(msg.ToParam())
	if err != nil {
		return nil, err
	}
	resp := &Response{Native: native, StopReason: string(msg.StopReason), RequestID: msg.ID}
	for _, block := range msg.Content {
		switch b := block.AsAny().(type) {
		case anthropic.TextBlock:
			resp.Text += b.Text
		case anthropic.ToolUseBlock:
			resp.ToolCalls = append(resp.ToolCalls, ToolCall{ID: b.ID, Name: b.Name, Input: b.Input})
		}
	}
	// input_tokens is only the uncached remainder of the prompt.
	write, read := int(msg.Usage.CacheCreationInputTokens), int(msg.Usage.CacheReadInputTokens)
	resp.Usage = usage(events.Usage{
		Provider: "anthropic", Model: req.Model,
		InputTokens: int(msg.Usage.InputTokens) + write + read, OutputTokens: int(msg.Usage.OutputTokens),
		CacheWriteTokens: write, CacheReadTokens: read,
		LatencyMS: time.Since(start).Milliseconds(), ProviderRequestID: msg.ID,
	})
	return resp, nil
}

func classifyAnthropic(err error) error {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		code, retryable := Classify(apiErr.StatusCode)
		e := &Error{Provider: "anthropic", Status: apiErr.StatusCode, Code: code, Retryable: retryable,
			Message: apiErr.Error(), RequestID: apiErr.RequestID}
		if apiErr.Response != nil {
			e.RetryAfter = ParseRetryAfter(apiErr.Response.Header.Get("Retry-After"))
		}
		return e
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	// Network errors and timeouts: the request may or may not have been
	// processed. Model calls have no side effects, so retrying is safe.
	return &Error{Provider: "anthropic", Code: "network_error", Message: err.Error(), Retryable: true}
}

// cacheHistory puts a cache breakpoint on the last block of the latest user
// turn and of the one before it. The first caches the conversation so far; the
// second is where the previous request wrote, so it is read even when the
// turns in between are longer than the API's 20-block lookback. With the
// system prompt's that is three of the four breakpoints a request may have.
// Assistant turns are sent as journaled and are never marked.
func cacheHistory(messages []anthropic.MessageParam) {
	left := 2
	for i := len(messages) - 1; i >= 0 && left > 0; i-- {
		user := messages[i].OfUser // nil for a replayed assistant turn
		if user == nil || len(user.Content) == 0 {
			continue
		}
		last := user.Content[len(user.Content)-1]
		if last.OfText != nil && last.OfText.Text == "" {
			continue // the API rejects a breakpoint on empty text
		}
		if cc := last.GetCacheControl(); cc != nil {
			*cc = anthropic.NewCacheControlEphemeralParam()
			left--
		}
	}
}

// usage prices a call from the list prices; an unknown model costs nothing
// here (see CheckCostLimit).
func usage(u events.Usage) events.Usage {
	if p, ok := PriceOf(u.Model); ok {
		u.CostUSD = p.Cost(u)
	}
	return u
}
