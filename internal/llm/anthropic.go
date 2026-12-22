package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/ssestream"
	"github.com/anthropics/anthropic-sdk-go/v2/shared"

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
	var msg *anthropic.Message
	var err error
	if req.OnDelta != nil {
		msg, err = a.stream(ctx, params, req.OnDelta)
	} else {
		msg, err = a.client.Messages.New(ctx, params)
	}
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

// stream makes the same request with "stream": true and accumulates the events
// into the message a plain request would have returned. A server that answers
// with plain JSON anyway (some gateways do) is read as such.
func (a *Anthropic) stream(ctx context.Context, params anthropic.MessageNewParams, onDelta func(string)) (*anthropic.Message, error) {
	var res *http.Response
	if err := a.client.Post(ctx, "v1/messages", params, &res, option.WithJSONSet("stream", true)); err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var msg anthropic.Message
	if !isEventStream(res) {
		return &msg, json.NewDecoder(res.Body).Decode(&msg)
	}

	stream := ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(res), nil)
	stopped := false
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return nil, err
		}
		switch {
		case ev.Type == "content_block_start" && ev.ContentBlock.Type == "text" && ev.ContentBlock.Text != "":
			onDelta(ev.ContentBlock.Text)
		case ev.Type == "content_block_delta" && ev.Delta.Type == "text_delta" && ev.Delta.Text != "":
			onDelta(ev.Delta.Text)
		case ev.Type == "message_stop":
			stopped = true
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	if !stopped {
		return nil, io.ErrUnexpectedEOF // cut off: what arrived is not the reply
	}
	return &msg, nil
}

// streamErrorStatus is the HTTP status each error type stands for, for an
// error that arrives inside a stream that had already answered 200.
var streamErrorStatus = map[shared.ErrorType]int{
	"invalid_request_error": 400, "authentication_error": 401, "billing_error": 402,
	"permission_error": 403, "not_found_error": 404, "rate_limit_error": 429,
	"api_error": 500, "timeout_error": 408, "overloaded_error": 529,
}

func classifyAnthropic(err error) error {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		status := apiErr.StatusCode
		if status < 300 { // mid-stream
			if status = streamErrorStatus[apiErr.Type()]; status == 0 {
				status = 500
			}
		}
		code, retryable := Classify(status)
		e := &Error{Provider: "anthropic", Status: status, Code: code, Retryable: retryable,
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
