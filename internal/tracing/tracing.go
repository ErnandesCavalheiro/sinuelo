// Package tracing turns the journal into OpenTelemetry traces.
//
// A run is one trace and its trace id is the run id, so every process that
// works on a run (API, workers, tool workers on other machines) adds spans to
// the same trace without passing context around: the journal already says
// which run an event belongs to. Spans are built after the fact from event
// timestamps, so a crash mid-step loses nothing; the retried attempt is a
// sibling span of the one that died.
package tracing

import (
	"context"
	"crypto/sha256"
	"strconv"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// Tracer emits spans for runs and steps.
type Tracer struct {
	tracer trace.Tracer
}

// New builds a Tracer on a provider. The provider must use IDGenerator() so
// that span ids come from the journal.
func New(tp trace.TracerProvider) *Tracer {
	return &Tracer{tracer: tp.Tracer("github.com/ErnandesCavalheiro/sinuelo")}
}

// TraceID is the trace that holds a run: the run id itself, so it can be
// found from `sinuelo runs show` or the API.
func TraceID(runID uuid.UUID) trace.TraceID { return trace.TraceID(runID) }

func spanID(parts ...string) trace.SpanID {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	var id trace.SpanID
	copy(id[:], h.Sum(nil))
	return id
}

func runSpanID(runID uuid.UUID) trace.SpanID { return spanID("run", runID.String()) }

// Journal is an observe.Observer hook.
func (t *Tracer) Journal(a store.Appended, agent string) {
	st := a.State
	for _, e := range a.Events {
		switch e.Type {
		case events.StepCompleted, events.StepFailed, events.StepUnknown, events.StepRetryScheduled:
			t.step(st, agent, e)
		case events.ApprovalDecided:
			t.approval(st, agent, e)
		case events.RunCompleted, events.RunFailed, events.RunCancelled:
			t.run(st, agent, e)
		}
	}
}

func (t *Tracer) start(runID uuid.UUID, id trace.SpanID, parent bool, name string, at time.Time, attrs ...attribute.KeyValue) trace.Span {
	ctx := context.WithValue(context.Background(), idsKey{}, ids{trace: TraceID(runID), span: id})
	if parent {
		ctx = trace.ContextWithRemoteSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: TraceID(runID), SpanID: runSpanID(runID), TraceFlags: trace.FlagsSampled, Remote: true}))
	}
	_, span := t.tracer.Start(ctx, name, trace.WithTimestamp(at), trace.WithAttributes(attrs...),
		trace.WithSpanKind(trace.SpanKindInternal))
	return span
}

func (t *Tracer) run(st *events.RunState, agent string, e events.Event) {
	span := t.start(st.RunID, runSpanID(st.RunID), false, "run "+agent, st.CreatedAt,
		attribute.String("sinuelo.run_id", st.RunID.String()),
		attribute.String("sinuelo.agent", agent),
		attribute.Int("sinuelo.agent_version", st.AgentVersion),
		attribute.Int("sinuelo.steps", len(st.Steps)),
		attribute.Float64("sinuelo.cost_usd", st.CostUSD),
		attribute.String("sinuelo.status", string(st.Status)))
	if st.Error != nil {
		span.SetStatus(codes.Error, st.Error.Code+": "+st.Error.Message)
	}
	span.End(trace.WithTimestamp(e.CreatedAt))
}

func (t *Tracer) step(st *events.RunState, agent string, e events.Event) {
	type payload struct {
		StepKey string            `json:"step_key"`
		Usage   *events.Usage     `json:"usage"`
		Error   *events.ErrorInfo `json:"error"`
	}
	p, _ := events.Decode[payload](e)
	s, ok := st.Step(p.StepKey)
	if !ok || s.StartedAt == nil {
		return
	}
	attempt := s.Attempt
	if attempt == 0 {
		attempt = 1
	}
	name := s.Name
	if name == "" {
		name = string(s.Type)
	}
	attrs := []attribute.KeyValue{
		attribute.String("sinuelo.run_id", st.RunID.String()),
		attribute.String("sinuelo.agent", agent),
		attribute.String("sinuelo.step_key", s.Key),
		attribute.String("sinuelo.step_type", string(s.Type)),
		attribute.Int("sinuelo.attempt", attempt),
		attribute.String("sinuelo.outcome", outcome(e.Type)),
	}
	if u := p.Usage; u != nil {
		attrs = append(attrs,
			attribute.String("gen_ai.system", u.Provider),
			attribute.String("gen_ai.request.model", u.Model),
			attribute.Int("gen_ai.usage.input_tokens", u.InputTokens),
			attribute.Int("gen_ai.usage.output_tokens", u.OutputTokens),
			attribute.Float64("sinuelo.cost_usd", u.CostUSD))
	}
	id := spanID("step", st.RunID.String(), s.Key, strconv.Itoa(attempt))
	span := t.start(st.RunID, id, true, name, *s.StartedAt, attrs...)
	if p.Error != nil {
		span.SetStatus(codes.Error, p.Error.Code+": "+p.Error.Message)
	} else if e.Type == events.StepUnknown {
		span.SetStatus(codes.Error, "outcome unknown")
	}
	span.End(trace.WithTimestamp(e.CreatedAt))
}

// approval spans show how long the run waited for a person.
func (t *Tracer) approval(st *events.RunState, agent string, e events.Event) {
	type payload struct {
		StepKey  string `json:"step_key"`
		Decision string `json:"decision"`
	}
	p, _ := events.Decode[payload](e)
	s, ok := st.Step(p.StepKey)
	if !ok || s.Approval == nil {
		return
	}
	span := t.start(st.RunID, spanID("approval", st.RunID.String(), s.Key), true, "approval "+s.Name, s.CreatedAt,
		attribute.String("sinuelo.run_id", st.RunID.String()),
		attribute.String("sinuelo.agent", agent),
		attribute.String("sinuelo.decision", p.Decision))
	span.End(trace.WithTimestamp(e.CreatedAt))
}

func outcome(t events.Type) string {
	switch t {
	case events.StepCompleted:
		return "completed"
	case events.StepFailed:
		return "failed"
	case events.StepUnknown:
		return "unknown"
	}
	return "retrying"
}

// IDGenerator gives spans the ids the journal implies. Install it on the
// provider with sdktrace.WithIDGenerator.
func IDGenerator() sdktrace.IDGenerator { return idGen{} }

type idsKey struct{}

type ids struct {
	trace trace.TraceID
	span  trace.SpanID
}

type idGen struct{}

func (idGen) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	v, _ := ctx.Value(idsKey{}).(ids)
	return v.trace, v.span
}

func (idGen) NewSpanID(ctx context.Context, _ trace.TraceID) trace.SpanID {
	v, _ := ctx.Value(idsKey{}).(ids)
	return v.span
}
