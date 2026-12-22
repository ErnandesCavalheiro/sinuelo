// Package tools executes the tool calls the Go worker makes itself: HTTP tools
// and tools of MCP servers. Worker tools run in the SDKs.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/llm"
)

type Executor struct {
	Type      string            `json:"type"`  // "http" | "mcp" | "worker"
	Queue     string            `json:"queue"` // worker: task queue (default "default")
	URL       string            `json:"url"`
	Tool      string            `json:"tool,omitempty"` // mcp: the server's name for the tool (default: the tool's name)
	TimeoutMS int               `json:"timeout_ms"`
	Headers   map[string]string `json:"headers"` // values "env:NAME" read the worker environment, see Policy
}

type Call struct {
	RunID          string          `json:"run_id"`
	StepKey        string          `json:"step_key"`
	IdempotencyKey string          `json:"idempotency_key"`
	Tool           string          `json:"tool"`
	Input          json.RawMessage `json:"input"`
	// Schema is the tool's input_schema. MCP needs it; it is not sent.
	Schema json.RawMessage `json:"-"`
}

// Outcome classes for a failed call (D5).
type FailureKind int

const (
	// Permanent: the tool rejected the call; retrying won't help.
	Permanent FailureKind = iota + 1
	// NotProcessed: the tool certainly did not run the call (refused,
	// rate-limited, unavailable, connection refused). Safe to retry.
	NotProcessed
	// Ambiguous: the call may or may not have taken effect (timeout, reset,
	// 5xx). Only idempotent tools may be retried.
	Ambiguous
)

type Error struct {
	Kind       FailureKind
	Status     int
	Message    string
	RetryAfter time.Duration
}

func (e *Error) Error() string { return e.Message }

var defaultPolicy = newPolicy()

// Execute runs the call on an HTTP endpoint or an MCP server. The policy is
// checked here, at execution time, so it also covers runs whose agent was
// registered before it. A nil policy grants no environment variable.
//
// A call the policy refuses is Permanent: nothing was sent, and only a change
// of configuration would make another attempt different.
func (x Executor) Execute(ctx context.Context, p *Policy, c Call) (json.RawMessage, error) {
	if p == nil {
		p = defaultPolicy
	}
	timeout := time.Duration(x.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	switch x.Type {
	case "http":
		return x.executeHTTP(ctx, timeout, p, c)
	case "mcp":
		return x.executeMCP(ctx, timeout, p, c)
	}
	return nil, &Error{Kind: Permanent, Message: fmt.Sprintf("unsupported executor %q", x.Type)}
}

// maxResponse bounds what is read from a tool.
const maxResponse = 8 << 20

// executeHTTP POSTs the call to the tool endpoint with an Idempotency-Key
// header that is stable across every attempt of the same step.
func (x Executor) executeHTTP(ctx context.Context, timeout time.Duration, p *Policy, c Call) (json.RawMessage, error) {
	ctx2, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	body, _ := json.Marshal(c)
	req, err := http.NewRequestWithContext(ctx2, http.MethodPost, x.URL, bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Kind: Permanent, Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", c.IdempotencyKey)
	// Without this, net/http sends a request with an Idempotency-Key again by
	// itself when a reused connection drops. Retries belong to the journal.
	req.GetBody = nil
	client, _, err := p.prepare(req, x.Headers)
	if err != nil {
		return nil, &Error{Kind: Permanent, Message: err.Error()}
	}

	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err() // run interrupted, not a tool failure
		}
		return nil, transportError(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponse))
	if err != nil {
		return nil, &Error{Kind: Ambiguous, Status: res.StatusCode, Message: "reading response: " + err.Error()}
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, statusError(res, raw)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(`null`), nil
	}
	if !json.Valid(raw) {
		b, _ := json.Marshal(string(raw))
		return b, nil
	}
	return raw, nil
}

// prepare checks the destination, adds the tool's headers to req and picks the
// client that may send it. It also returns the values read from the
// environment, so they can be kept out of error messages.
func (p *Policy) prepare(req *http.Request, headers map[string]string) (*http.Client, []string, error) {
	client, err := p.client(req)
	if err != nil {
		return nil, nil, err
	}
	host, port := target(req.URL)
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	slices.Sort(names) // the same error every time
	var secrets []string
	for _, k := range names {
		v := headers[k]
		if name, ok := strings.CutPrefix(v, "env:"); ok {
			if v, err = p.readEnv(k, name, host, port); err != nil {
				return nil, nil, err
			}
			secrets = append(secrets, v)
		}
		req.Header.Set(k, v)
	}
	return client, secrets, nil
}

// transportError classifies a request that got no response.
func transportError(err error) *Error {
	switch {
	case errors.Is(err, errBlockedAddr):
		// Refused while connecting: nothing was sent.
		return &Error{Kind: Permanent, Message: err.Error()}
	case isConnRefused(err):
		return &Error{Kind: NotProcessed, Message: err.Error()}
	}
	return &Error{Kind: Ambiguous, Message: err.Error()}
}

// statusError classifies a response that is not a success (2xx).
func statusError(res *http.Response, raw []byte) *Error {
	switch s := res.StatusCode; {
	case s == http.StatusTemporaryRedirect || s == http.StatusPermanentRedirect:
		// "Send the same request over there": it was not handled here.
		return &Error{Kind: Permanent, Status: s, Message: redirectMessage(res)}
	case s >= 300 && s < 400:
		// 301, 302 and 303 are also how a handled POST is answered (D5).
		return &Error{Kind: Ambiguous, Status: s, Message: redirectMessage(res)}
	case s == 429 || s == 503:
		return &Error{Kind: NotProcessed, Status: s, Message: fmt.Sprintf("tool returned %d", s),
			RetryAfter: llm.ParseRetryAfter(res.Header.Get("Retry-After"))}
	case s == 408 || s >= 500:
		return &Error{Kind: Ambiguous, Status: s, Message: fmt.Sprintf("tool returned %d: %s", s, snippet(raw))}
	default:
		return &Error{Kind: Permanent, Status: s, Message: fmt.Sprintf("tool returned %d: %s", s, snippet(raw))}
	}
}

// redirectMessage names the destination so the operator can fix the tool's URL,
// without the parts of a URL that tend to carry tokens.
func redirectMessage(res *http.Response) string {
	msg := fmt.Sprintf("tool returned %d, a redirect; redirects are not followed, so the tool URL must be the final address", res.StatusCode)
	if loc, err := res.Location(); err == nil {
		clean := url.URL{Scheme: loc.Scheme, Host: loc.Host, Path: loc.Path}
		msg += " (Location: " + snippet([]byte(clean.String())) + ")"
	}
	return msg
}

func isConnRefused(err error) bool {
	var opErr interface{ Timeout() bool }
	if errors.As(err, &opErr) && opErr.Timeout() {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "connection refused") || strings.Contains(msg, "actively refused") ||
		strings.Contains(msg, "no such host")
}

func snippet(b []byte) string {
	s := string(b)
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
