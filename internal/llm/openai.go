package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

// OpenAI calls the Chat Completions API over plain HTTP.
type OpenAI struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

func NewOpenAI(apiKey, baseURL string) *OpenAI {
	if baseURL == "" {
		baseURL = "https://api.openai.com"
	}
	return &OpenAI{apiKey: apiKey, baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 10 * time.Minute}}
}

func (o *OpenAI) Name() string { return "openai" }

type oaMessage struct {
	Role       string          `json:"role"`
	Content    *string         `json:"content,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

func (o *OpenAI) Complete(ctx context.Context, req Request) (*Response, error) {
	var msgs []any
	if req.System != "" {
		msgs = append(msgs, oaMessage{Role: "system", Content: &req.System})
	}
	for _, t := range req.Turns {
		switch t.Role {
		case TurnUser:
			text := t.Text
			msgs = append(msgs, oaMessage{Role: "user", Content: &text})
		case TurnAssistant:
			msgs = append(msgs, t.Native)
		case TurnToolResults:
			for _, r := range t.Results {
				content := r.Content
				if r.IsError {
					content = "ERROR: " + content
				}
				msgs = append(msgs, oaMessage{Role: "tool", ToolCallID: r.CallID, Content: &content})
			}
		}
	}
	body := map[string]any{"model": req.Model, "messages": msgs}
	if req.MaxTokens > 0 {
		body["max_completion_tokens"] = req.MaxTokens
	}
	if len(req.Tools) > 0 {
		var tools []any
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
				"name": t.Name, "description": t.Description, "parameters": t.InputSchema}})
		}
		body["tools"] = tools
	}
	if req.OnDelta != nil {
		body["stream"] = true
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/v1/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+o.apiKey)

	start := time.Now()
	res, err := o.http.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, &Error{Provider: "openai", Code: "network_error", Message: err.Error(), Retryable: true}
	}
	defer res.Body.Close()
	reqID := res.Header.Get("x-request-id")
	var raw []byte
	// A server that answers with plain JSON to a streaming request (some
	// gateways do) is read as usual.
	if res.StatusCode < 300 && req.OnDelta != nil && isEventStream(res) {
		raw, err = readOpenAIStream(res.Body, req.OnDelta)
	} else {
		raw, err = io.ReadAll(io.LimitReader(res.Body, 32<<20))
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		var le *Error
		if errors.As(err, &le) {
			le.RequestID, le.RetryAfter = reqID, ParseRetryAfter(res.Header.Get("Retry-After"))
			return nil, le
		}
		return nil, &Error{Provider: "openai", Code: "network_error", Message: err.Error(), Retryable: true}
	}
	if res.StatusCode >= 300 {
		code, retryable := Classify(res.StatusCode)
		// OpenAI answers 429 to an account without credit too; waiting
		// does not fix that.
		var apiErr struct {
			Error struct {
				Code string `json:"code"`
				Type string `json:"type"`
			} `json:"error"`
		}
		if res.StatusCode == http.StatusTooManyRequests && json.Unmarshal(raw, &apiErr) == nil &&
			(apiErr.Error.Code == "insufficient_quota" || apiErr.Error.Type == "insufficient_quota") {
			code, retryable = "insufficient_quota", false
		}
		return nil, &Error{Provider: "openai", Status: res.StatusCode, Code: code, Retryable: retryable,
			Message: truncate(string(raw), 500), RetryAfter: ParseRetryAfter(res.Header.Get("Retry-After")), RequestID: reqID}
	}

	var out struct {
		ID      string `json:"id"`
		Choices []struct {
			Message      json.RawMessage `json:"message"`
			FinishReason string          `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		return nil, &Error{Provider: "openai", Code: "bad_response", Message: fmt.Sprintf("decode response: %v", err), Retryable: true}
	}
	var m struct {
		Content   *string `json:"content"`
		Refusal   *string `json:"refusal"`
		ToolCalls []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	}
	native := out.Choices[0].Message
	_ = json.Unmarshal(native, &m)
	if m.Refusal != nil && *m.Refusal != "" {
		return nil, &Error{Provider: "openai", Code: "refusal", Message: *m.Refusal}
	}
	resp := &Response{Native: native, StopReason: out.Choices[0].FinishReason, RequestID: out.ID}
	if m.Content != nil {
		resp.Text = *m.Content
	}
	for _, tc := range m.ToolCalls {
		args := json.RawMessage(tc.Function.Arguments)
		if !json.Valid(args) {
			args = json.RawMessage(`{}`)
		}
		resp.ToolCalls = append(resp.ToolCalls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Input: args})
	}
	// prompt_tokens includes the cached ones.
	resp.Usage = usage(events.Usage{
		Provider: "openai", Model: req.Model,
		InputTokens: out.Usage.PromptTokens, OutputTokens: out.Usage.CompletionTokens,
		CacheReadTokens: out.Usage.PromptTokensDetails.CachedTokens,
		LatencyMS:       time.Since(start).Milliseconds(), ProviderRequestID: out.ID,
	})
	return resp, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
