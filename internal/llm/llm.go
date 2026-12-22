// Package llm is the provider-neutral model interface. Each adapter keeps the
// assistant turn in its provider-native JSON so a conversation can be replayed
// byte-for-byte from the journal (thinking blocks, tool-call ids, etc).
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type ToolResult struct {
	CallID  string `json:"call_id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
}

type TurnRole string

const (
	TurnUser        TurnRole = "user"
	TurnAssistant   TurnRole = "assistant"
	TurnToolResults TurnRole = "tool_results"
)

// Turn is one entry of the conversation rebuilt from the journal.
type Turn struct {
	Role    TurnRole
	Text    string          // user
	Native  json.RawMessage // assistant, provider-native
	Results []ToolResult    // tool_results
}

type Request struct {
	Model     string
	System    string
	Tools     []ToolDef
	Turns     []Turn
	MaxTokens int
	Effort    string
	// SingleCall says no later request will extend this one, so caching its
	// history would only cost the write premium.
	SingleCall bool
	// OnDelta, when set, makes the call use the provider's streaming API and
	// receives the reply's text as it is written, in order. The Response is
	// the same either way; OnDelta is called on the goroutine of Complete.
	OnDelta func(text string)
}

// Response is journaled as the LLM step's output.
type Response struct {
	Native     json.RawMessage `json:"native"`
	Text       string          `json:"text"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
	StopReason string          `json:"stop_reason"`
	RequestID  string          `json:"request_id,omitempty"`
	Usage      events.Usage    `json:"usage"`
}

type Provider interface {
	Name() string
	Complete(ctx context.Context, req Request) (*Response, error)
}

// Error is a classified provider failure (spec section 9).
type Error struct {
	Provider   string
	Status     int
	Code       string
	Message    string
	Retryable  bool
	RetryAfter time.Duration
	RequestID  string
}

func (e *Error) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("can't reach %s: %s", e.Provider, netCause(e.Message))
	}
	return fmt.Sprintf("%s returned %d %s: %s", e.Provider, e.Status, e.Code, e.Message)
}

var dialAddr = regexp.MustCompile(`dial tcp ([^ ]+?):? `)

// netCause shortens Go's network errors ("Post \"https://...\": dial tcp
// 127.0.0.1:8199: connectex: No connection could be made...") to what a
// person needs: what failed and where.
func netCause(msg string) string {
	where := ""
	if m := dialAddr.FindStringSubmatch(msg); m != nil {
		where = " (" + strings.TrimSuffix(m[1], ":") + ")"
	}
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "refused") || strings.Contains(low, "no connection could be made"):
		return "connection refused" + where
	case strings.Contains(low, "no such host"):
		return "unknown host" + where
	case strings.Contains(low, "timeout") || strings.Contains(low, "deadline exceeded"):
		return "timed out" + where
	case strings.Contains(low, "connection reset") || strings.Contains(low, "forcibly closed"):
		return "connection reset" + where
	case strings.Contains(low, "eof"):
		return "connection closed unexpectedly" + where
	}
	return msg
}

// Classify maps an HTTP status to retryability.
func Classify(status int) (code string, retryable bool) {
	switch {
	case status == 429:
		return "rate_limited", true
	case status == 408:
		return "timeout", true
	case status == 409:
		return "conflict", true
	case status == 529:
		return "overloaded", true
	case status >= 500:
		return "server_error", true
	case status == 401 || status == 403:
		return "authentication_error", false
	case status == 400 || status == 404 || status == 413 || status == 422:
		return "invalid_request", false
	default:
		return "http_" + strconv.Itoa(status), false
	}
}

// ParseRetryAfter reads a Retry-After header (seconds or HTTP date).
func ParseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 {
		return time.Duration(s * float64(time.Second))
	}
	if t, err := time.Parse(time.RFC1123, v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
