// Package tools executes tool calls. Phase 3 supports HTTP tools; Python
// tool workers come with the SDK (Phase 4).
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
	Type      string            `json:"type"`  // "http" | "worker"
	Queue     string            `json:"queue"` // worker: task queue (default "default")
	URL       string            `json:"url"`
	TimeoutMS int               `json:"timeout_ms"`
	Headers   map[string]string `json:"headers"` // values "env:NAME" read the worker environment, see Policy
}

type Call struct {
	RunID          string          `json:"run_id"`
	StepKey        string          `json:"step_key"`
	IdempotencyKey string          `json:"idempotency_key"`
	Tool           string          `json:"tool"`
	Input          json.RawMessage `json:"input"`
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

// Execute POSTs the call to the tool endpoint with an Idempotency-Key header
// that is stable across every attempt of the same step. The policy is checked
// here, at execution time, so it also covers runs whose agent was registered
// before it. A nil policy grants no environment variable.
//
// A call the policy refuses is Permanent: nothing was sent, and only a change
// of configuration would make another attempt different.
func (x Executor) Execute(ctx context.Context, p *Policy, c Call) (json.RawMessage, error) {
	if p == nil {
		p = defaultPolicy
	}
	if x.Type != "http" {
		return nil, &Error{Kind: Permanent, Message: fmt.Sprintf("unsupported executor %q", x.Type)}
	}
	timeout := time.Duration(x.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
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
	client, err := p.client(req)
	if err != nil {
		return nil, &Error{Kind: Permanent, Message: err.Error()}
	}
	host, port := target(req.URL)
	names := make([]string, 0, len(x.Headers))
	for k := range x.Headers {
		names = append(names, k)
	}
	slices.Sort(names) // the same error every time
	for _, k := range names {
		v := x.Headers[k]
		if name, ok := strings.CutPrefix(v, "env:"); ok {
			if v, err = p.readEnv(k, name, host, port); err != nil {
				return nil, &Error{Kind: Permanent, Message: err.Error()}
			}
		}
		req.Header.Set(k, v)
	}

	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err() // run interrupted, not a tool failure
		}
		if errors.Is(err, errBlockedAddr) {
			// Refused while connecting: nothing was sent.
			return nil, &Error{Kind: Permanent, Message: err.Error()}
		}
		if isConnRefused(err) {
			return nil, &Error{Kind: NotProcessed, Message: err.Error()}
		}
		return nil, &Error{Kind: Ambiguous, Message: err.Error()}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, &Error{Kind: Ambiguous, Status: res.StatusCode, Message: "reading response: " + err.Error()}
	}

	switch s := res.StatusCode; {
	case s == http.StatusTemporaryRedirect || s == http.StatusPermanentRedirect:
		// "Send the same request over there": it was not handled here.
		return nil, &Error{Kind: Permanent, Status: s, Message: redirectMessage(res)}
	case s >= 300 && s < 400:
		// 301, 302 and 303 are also how a handled POST is answered (D5).
		return nil, &Error{Kind: Ambiguous, Status: s, Message: redirectMessage(res)}
	case s >= 200 && s < 300:
		if len(bytes.TrimSpace(raw)) == 0 {
			return json.RawMessage(`null`), nil
		}
		if !json.Valid(raw) {
			b, _ := json.Marshal(string(raw))
			return b, nil
		}
		return raw, nil
	case s == 429 || s == 503:
		return nil, &Error{Kind: NotProcessed, Status: s, Message: fmt.Sprintf("tool returned %d", s),
			RetryAfter: llm.ParseRetryAfter(res.Header.Get("Retry-After"))}
	case s == 408 || s >= 500:
		return nil, &Error{Kind: Ambiguous, Status: s, Message: fmt.Sprintf("tool returned %d: %s", s, snippet(raw))}
	default:
		return nil, &Error{Kind: Permanent, Status: s, Message: fmt.Sprintf("tool returned %d: %s", s, snippet(raw))}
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
