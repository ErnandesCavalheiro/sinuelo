package observe

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/logx"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// timeline feeds events one append at a time, as the store would, and
// returns what a person would see in the terminal.
func timeline(t *testing.T, level slog.Level, batches ...[]events.Event) []string {
	t.Helper()
	var buf bytes.Buffer
	o := &Observer{Log: slog.New(logx.NewPretty(&buf, level, false))}
	runID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	o.SetAgentName(agentID, "support")
	st := events.NewRunState(runID)
	seq := int64(0)
	for i, b := range batches {
		for j := range b {
			seq++
			b[j].Sequence = seq
			b[j].CreatedAt = time.Now()
			if b[j].Type == events.RunCreated {
				var p events.RunCreatedPayload
				_ = json.Unmarshal(b[j].Payload, &p)
				p.AgentID = agentID
				b[j] = events.MustNew(events.RunCreated, p)
				b[j].Sequence, b[j].CreatedAt = seq, time.Now()
			}
			if err := st.Apply(b[j]); err != nil {
				t.Fatalf("batch %d event %d: %v", i, j, err)
			}
		}
		o.Observe(store.Appended{TenantID: uuid.Must(uuid.NewV7()), State: st, Events: b})
	}
	out := strings.TrimSpace(buf.String())
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func ev(tp events.Type, p any) events.Event { return events.MustNew(tp, p) }

func created() []events.Event {
	return []events.Event{ev(events.RunCreated, events.RunCreatedPayload{AgentVersion: 2, Input: json.RawMessage(`{"message":"close account 42"}`)})}
}

func scheduled(key, name string, tp domain.StepType) events.Event {
	return ev(events.StepScheduled, events.StepScheduledPayload{StepKey: key, StepID: uuid.Must(uuid.NewV7()), StepType: tp, Name: name, IdempotencyKey: "r:" + key})
}

func TestTimelineHappyPath(t *testing.T) {
	lines := timeline(t, slog.LevelInfo,
		created(),
		[]events.Event{ev(events.RunStarted, events.RunStartedPayload{WorkerID: "w1"})},
		[]events.Event{scheduled("llm:1", "model", domain.StepLLMCall), ev(events.StepStarted, events.StepRefPayload{StepKey: "llm:1"})},
		[]events.Event{ev(events.StepCompleted, events.StepCompletedPayload{StepKey: "llm:1", Output: json.RawMessage(`{}`),
			Usage: &events.Usage{Model: "claude-opus-5-5", InputTokens: 12000, OutputTokens: 48, CostUSD: 0.0491}})},
		[]events.Event{ev(events.RunCompleted, events.RunCompletedPayload{Output: json.RawMessage(`{"text":"done"}`)})},
	)
	want := []string{
		`support v2  ○ created · "close account 42"`,
		`▶ started · on w1`,
		`model #1  ✓ replied`,
		`12.0k→48 tok · $0.05`,
		`■ completed · 1 step · $0.05`,
	}
	assertLines(t, lines, want, 4)
}

func TestTimelineRetryIsOneLine(t *testing.T) {
	retryAt := time.Now().Add(2 * time.Second)
	lines := timeline(t, slog.LevelInfo,
		created(),
		[]events.Event{ev(events.RunStarted, events.RunStartedPayload{WorkerID: "w1"})},
		[]events.Event{scheduled("llm:1", "model", domain.StepLLMCall), ev(events.StepStarted, events.StepRefPayload{StepKey: "llm:1"})},
		[]events.Event{
			ev(events.StepRetryScheduled, events.StepRetryScheduledPayload{StepKey: "llm:1", RetryAt: retryAt,
				Error: events.ErrorInfo{Code: "overloaded", Message: "anthropic returned 529 overloaded: Overloaded"}}),
			ev(events.RunWaiting, events.ReasonPayload{Reason: "retry:llm:1", Until: &retryAt}),
		},
		[]events.Event{ev(events.RunResumed, events.ReasonPayload{Reason: "timer_due"})},
		[]events.Event{ev(events.RunStarted, events.RunStartedPayload{WorkerID: "w2"}), ev(events.StepRequeued, events.StepRefPayload{StepKey: "llm:1", Reason: "retry_due"})},
	)
	assertLines(t, lines, []string{"○ created", "▶ started", "↻ retrying in", "attempt 1 failed: anthropic returned 529"}, 3)
}

func TestTimelineFailureSaidOnce(t *testing.T) {
	lines := timeline(t, slog.LevelInfo,
		created(),
		[]events.Event{ev(events.RunStarted, events.RunStartedPayload{WorkerID: "w1"})},
		[]events.Event{scheduled("llm:1", "model", domain.StepLLMCall), ev(events.StepStarted, events.StepRefPayload{StepKey: "llm:1"})},
		[]events.Event{
			ev(events.StepFailed, events.StepFailedPayload{StepKey: "llm:1", Error: events.ErrorInfo{Code: "invalid_request", Message: "bad tool schema"}}),
			ev(events.RunFailed, events.RunFailedPayload{Error: events.ErrorInfo{Code: "invalid_request", Message: "bad tool schema"}}),
		},
	)
	assertLines(t, lines, []string{"○ created", "▶ started", "✗ failed · model #1: invalid_request: bad tool schema"}, 3)
}

func TestTimelineTellsWhatToRun(t *testing.T) {
	apID := uuid.MustParse("01a26331-2f89-72e9-a954-f35ced87fc10")
	lines := timeline(t, slog.LevelInfo,
		created(),
		[]events.Event{ev(events.RunStarted, events.RunStartedPayload{WorkerID: "w1"})},
		[]events.Event{scheduled("tool:1:x", "close_account", domain.StepToolCall)},
		[]events.Event{
			ev(events.ApprovalRequested, events.ApprovalRequestedPayload{ApprovalID: apID, StepKey: "tool:1:x", Tool: "close_account"}),
			ev(events.RunSuspended, events.ReasonPayload{Reason: "approval_required"}),
		},
	)
	assertLines(t, lines, []string{"○ created", "▶ started", "close_account #1  ⏸ needs approval · sinuelo approvals approve ed87fc10"}, 3)
}

func assertLines(t *testing.T, got, want []string, n int) {
	t.Helper()
	if len(got) != n {
		t.Fatalf("got %d lines, want %d:\n%s", len(got), n, strings.Join(got, "\n"))
	}
	all := strings.Join(got, "\n")
	squash := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	for _, w := range want {
		if !strings.Contains(squash(all), squash(w)) {
			t.Errorf("missing %q in:\n%s", w, all)
		}
	}
	for _, l := range got {
		if strings.Contains(l, "=") {
			t.Errorf("machine fields leaked into the pretty line: %s", l)
		}
	}
}
