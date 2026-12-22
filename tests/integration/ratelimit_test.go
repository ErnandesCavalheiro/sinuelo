package integration

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

func repeat(n int, reply func(http.ResponseWriter)) []func(http.ResponseWriter) {
	return slices.Repeat([]func(http.ResponseWriter){reply}, n)
}

func rateLimited(headers ...string) func(http.ResponseWriter) {
	return anthropicError(429, "rate_limit_error", headers...)
}

func (e *env) throttledRun(t *testing.T, cfg map[string]any, script ...func(http.ResponseWriter)) (*scripted, uuid.UUID) {
	t.Helper()
	drainQueue(t)
	model := newScripted(t, script...)
	startLLMWorker(t, model.URL, "")
	c := map[string]any{"model": "anthropic:claude-opus-5-5"}
	for k, v := range cfg {
		c[k] = v
	}
	return model, e.startRun(e.llmAgent(c))
}

var quickRetry = map[string]any{"max_attempts": 3, "initial_interval_ms": 5, "max_interval_ms": 20}

// Rate limits outlast max_attempts, and do not use up what other errors get.
func TestRateLimitsAreNotCountedAsAttempts(t *testing.T) {
	e := newEnv(t)
	script := append(repeat(4, rateLimited()), anthropicError(529, "overloaded_error"),
		anthropicError(500, "api_error"), anthropicError(500, "api_error"), anthropicText("done"))
	model, runID := e.throttledRun(t, map[string]any{"retry": quickRetry, "rate_limit_max_wait_seconds": 60}, script...)
	e.waitStatus(runID, domain.RunCompleted, 20*time.Second)
	if model.calls() != 8 {
		t.Fatalf("calls = %d", model.calls())
	}
	e.check()
}

func TestOtherErrorsKeepTheirLimit(t *testing.T) {
	e := newEnv(t)
	script := append(repeat(4, rateLimited()), repeat(3, anthropicError(500, "api_error"))...)
	model, runID := e.throttledRun(t, map[string]any{"retry": quickRetry, "rate_limit_max_wait_seconds": 60}, script...)
	r := e.waitStatus(runID, domain.RunFailed, 20*time.Second)
	if model.calls() != 7 || !strings.Contains(string(r.Error), `"server_error"`) {
		t.Fatalf("calls = %d, error = %s", model.calls(), r.Error)
	}
}

func TestExplicitRetryStillLimitsRateLimits(t *testing.T) {
	e := newEnv(t)
	model, runID := e.throttledRun(t, map[string]any{"retry": quickRetry}, repeat(3, rateLimited())...)
	r := e.waitStatus(runID, domain.RunFailed, 10*time.Second)
	if model.calls() != 3 || !strings.Contains(string(r.Error), `"rate_limited"`) {
		t.Fatalf("calls = %d, error = %s", model.calls(), r.Error)
	}
}

func TestRateLimitBudgetEnds(t *testing.T) {
	e := newEnv(t)
	start := time.Now()
	model, runID := e.throttledRun(t, map[string]any{"retry": quickRetry, "rate_limit_max_wait_seconds": 1}, repeat(200, rateLimited())...)
	r := e.waitStatus(runID, domain.RunFailed, 20*time.Second)
	// 5 ms doubling to 20 ms (more than a sixtieth of the second): about 50.
	if took := time.Since(start); took < time.Second || model.calls() > 80 || model.calls() < 10 {
		t.Fatalf("gave up after %s and %d calls", took, model.calls())
	}
	if !strings.Contains(string(r.Error), "rate_limit_max_wait_seconds") {
		t.Fatalf("error = %s", r.Error)
	}
	e.check()
}

func TestRetryAfterBeyondTheBudgetFailsAtOnce(t *testing.T) {
	e := newEnv(t)
	model, runID := e.throttledRun(t, map[string]any{"rate_limit_max_wait_seconds": 60}, rateLimited("Retry-After", "600"))
	e.waitStatus(runID, domain.RunFailed, 10*time.Second)
	if model.calls() != 1 {
		t.Fatalf("calls = %d", model.calls())
	}
}

// A wait that would outlast max_duration suspends the run; resumed with more
// time, it retries when the provider said and finishes.
func TestRateLimitWaitIsBoundedByMaxDuration(t *testing.T) {
	e := newEnv(t)
	drainQueue(t)
	model := newScripted(t, rateLimited("Retry-After", "3"), anthropicText("done"))
	startLLMWorker(t, model.URL, "")
	agentID := e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5"})
	var run store.Run
	e.do("POST", "/v1/runs", map[string]any{"agent_id": agentID, "input": map[string]any{"message": "go"},
		"limits": map[string]any{"max_duration_seconds": 2}}, nil, &run)
	r := e.waitStatus(run.ID, domain.RunSuspended, 10*time.Second)
	if *r.SuspendReason != "limit_exceeded:max_duration" {
		t.Fatalf("reason = %s", *r.SuspendReason)
	}
	if code := e.do("POST", "/v1/runs/"+run.ID.String()+"/resume", map[string]any{"limits": map[string]any{"max_duration_seconds": 60}}, nil, nil); code != 200 {
		t.Fatalf("resume: %d", code)
	}
	if r := e.waitStatus(run.ID, domain.RunWaiting, 5*time.Second); *r.SuspendReason != "retry:llm:1" {
		t.Fatalf("reason = %s", *r.SuspendReason)
	}
	e.waitStatus(run.ID, domain.RunCompleted, 10*time.Second)
	if model.calls() != 2 || e.count(run.ID, events.StepRetryScheduled) != 1 {
		t.Fatalf("calls = %d", model.calls())
	}
}
