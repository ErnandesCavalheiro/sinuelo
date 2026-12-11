package tracing

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// Two processes see different parts of one run (a worker that crashed mid
// step, and the one that finished it). Their spans must form one trace.
func TestOneTracePerRunAcrossProcesses(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	newTracer := func() *Tracer {
		return New(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec), sdktrace.WithIDGenerator(IDGenerator())))
	}
	workerA, workerB := newTracer(), newTracer()

	runID := uuid.Must(uuid.NewV7())
	st := events.NewRunState(runID)
	t0 := time.Now()
	apply := func(tr *Tracer, at time.Duration, evs ...events.Event) {
		for i := range evs {
			evs[i].Sequence = st.LastSequence + 1
			evs[i].CreatedAt = t0.Add(at)
			if err := st.Apply(evs[i]); err != nil {
				t.Fatal(err)
			}
		}
		tr.Journal(store.Appended{State: st, Events: evs}, "support")
	}
	apply(workerA, 0, events.MustNew(events.RunCreated, events.RunCreatedPayload{AgentVersion: 1, Input: json.RawMessage(`{}`)}))
	apply(workerA, 0, events.MustNew(events.RunStarted, events.RunStartedPayload{WorkerID: "a"}))
	apply(workerA, 0, events.MustNew(events.StepScheduled, events.StepScheduledPayload{StepKey: "llm:1", StepID: uuid.Must(uuid.NewV7()),
		StepType: domain.StepLLMCall, Name: "model", IdempotencyKey: "k"}),
		events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: "llm:1"}))
	apply(workerA, time.Second, events.MustNew(events.StepRetryScheduled, events.StepRetryScheduledPayload{StepKey: "llm:1",
		RetryAt: t0.Add(2 * time.Second), Error: events.ErrorInfo{Code: "overloaded", Message: "busy", Retryable: true}}))
	// worker A dies; B takes over.
	apply(workerB, 2*time.Second, events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: "llm:1"}))
	apply(workerB, 3*time.Second, events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: "llm:1", Output: json.RawMessage(`{}`),
		Usage: &events.Usage{Provider: "anthropic", Model: "claude-opus-5-5", InputTokens: 10, OutputTokens: 2}}))
	apply(workerB, 3*time.Second, events.MustNew(events.RunCompleted, events.RunCompletedPayload{Output: json.RawMessage(`{}`)}))

	spans := rec.Ended()
	if len(spans) != 3 {
		t.Fatalf("want run + 2 attempts, got %d spans", len(spans))
	}
	var root sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.SpanContext().TraceID() != TraceID(runID) {
			t.Fatalf("span %q is in trace %s, want the run's", s.Name(), s.SpanContext().TraceID())
		}
		if !s.Parent().IsValid() {
			root = s
		}
	}
	if root == nil || root.Name() != "run support" || root.EndTime().Sub(root.StartTime()) != 3*time.Second {
		t.Fatalf("bad root span: %+v", root)
	}
	for _, s := range spans {
		if s != root && s.Parent().SpanID() != root.SpanContext().SpanID() {
			t.Errorf("attempt %q is not a child of the run span", s.Name())
		}
	}
	if spans[0].SpanContext().SpanID() == spans[1].SpanContext().SpanID() {
		t.Error("the two attempts share a span id")
	}
}
