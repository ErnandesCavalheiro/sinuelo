package metrics

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

func TestJournalToPrometheus(t *testing.T) {
	r := New()
	st := events.NewRunState(uuid.Must(uuid.NewV7()))
	t0 := time.Now()
	feed := func(at time.Duration, evs ...events.Event) {
		for i := range evs {
			evs[i].Sequence = st.LastSequence + 1
			evs[i].CreatedAt = t0.Add(at)
			if err := st.Apply(evs[i]); err != nil {
				t.Fatal(err)
			}
		}
		r.Journal(store.Appended{State: st, Events: evs}, "support")
	}
	feed(0, events.MustNew(events.RunCreated, events.RunCreatedPayload{AgentVersion: 1, Input: json.RawMessage(`{}`)}))
	feed(0, events.MustNew(events.RunStarted, events.RunStartedPayload{WorkerID: "w"}))
	feed(0, events.MustNew(events.StepScheduled, events.StepScheduledPayload{StepKey: "llm:1", StepID: uuid.Must(uuid.NewV7()),
		StepType: domain.StepLLMCall, Name: "model", IdempotencyKey: "k"}),
		events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: "llm:1"}))
	feed(300*time.Millisecond, events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: "llm:1", Output: json.RawMessage(`{}`),
		Usage: &events.Usage{Model: "claude-opus-5-5", InputTokens: 100, CacheReadTokens: 60, OutputTokens: 20, CostUSD: 0.0008}}))
	feed(2*time.Second, events.MustNew(events.RunCompleted, events.RunCompletedPayload{Output: json.RawMessage(`{}`)}))

	var b strings.Builder
	r.Write(&b)
	out := b.String()
	for _, want := range []string{
		`# TYPE sinuelo_steps_total counter`,
		`sinuelo_steps_total{agent="support",type="LLM_CALL",name="model",outcome="completed"} 1`,
		`sinuelo_step_duration_seconds_bucket{agent="support",type="LLM_CALL",name="model",outcome="completed",le="0.25"} 0`,
		`sinuelo_step_duration_seconds_bucket{agent="support",type="LLM_CALL",name="model",outcome="completed",le="0.5"} 1`,
		`sinuelo_llm_tokens_total{agent="support",model="claude-opus-5-5",direction="input"} 100`,
		`sinuelo_llm_cached_tokens_total{agent="support",model="claude-opus-5-5",cache="read"} 60`,
		`sinuelo_llm_cost_usd_total{agent="support",model="claude-opus-5-5"} 0.0008`,
		`sinuelo_runs_finished_total{agent="support",status="COMPLETED"} 1`,
		`sinuelo_run_duration_seconds_count{agent="support",status="COMPLETED"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s\n---\n%s", want, out)
		}
	}
}

func TestLabelEscaping(t *testing.T) {
	r := New()
	r.Add("x_total", "x", 1, "name", "a\"b\\c\nd")
	var b strings.Builder
	r.Write(&b)
	if !strings.Contains(b.String(), `x_total{name="a\"b\\c\nd"} 1`) {
		t.Fatal(b.String())
	}
}
