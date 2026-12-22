// Package observe turns committed journal events into log lines (and, via
// hooks, metrics). Everything a run does is in its journal, so logging from
// the journal shows exactly what happened: never more, never less.
package observe

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/logx"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// Observer logs journal appends and forwards them to hooks (metrics, traces).
type Observer struct {
	Log   *slog.Logger
	Store *store.Store
	// Hooks see every append after commit, with the agent's name ("" when
	// unknown): metrics and tracing hang off these.
	Hooks []func(a store.Appended, agent string)

	mu     sync.Mutex
	agents map[uuid.UUID]string
}

// SetAgentName lets callers without a store (the CLI) label runs.
func (o *Observer) SetAgentName(id uuid.UUID, name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.agents == nil {
		o.agents = map[uuid.UUID]string{}
	}
	o.agents[id] = name
}

// Attach makes the store report to o.
func (o *Observer) Attach() { o.Store.Observer = o.Observe }

func (o *Observer) Observe(a store.Appended) {
	name := o.agentName(a)
	for _, h := range o.Hooks {
		h(a, name)
	}
	if o.Log == nil {
		return
	}
	agent := "run"
	if name != "" {
		agent = fmt.Sprintf("%s v%d", name, a.State.AgentVersion)
	}
	runFails := false
	for _, e := range a.Events {
		runFails = runFails || e.Type == events.RunFailed
	}
	var failedStep *events.StepState
	for _, e := range a.Events {
		line, ok := describe(a.State, e)
		if !ok {
			continue
		}
		// A step failure that fails the run is said once, on the run's line.
		if e.Type == events.StepFailed && runFails {
			failedStep = line.step
			continue
		}
		if e.Type == events.RunFailed && failedStep != nil {
			line.detail = stepLabel(failedStep) + ": " + line.detail
		}
		attrs := []any{"event", string(e.Type), "run_id", a.State.RunID.String()}
		if a.TenantID != uuid.Nil {
			attrs = append(attrs, "tenant_id", a.TenantID.String())
		}
		attrs = append(attrs, "agent", agent, "symbol", line.symbol, "tone", line.tone)
		subject := agent
		if line.step != nil {
			subject = stepLabel(line.step)
			attrs = append(attrs, "step_key", line.step.Key)
		}
		attrs = append(attrs, "subject", subject, "detail", line.detail)
		attrs = append(attrs, line.fields...)
		o.Log.Log(context.Background(), line.level, line.msg, attrs...)
	}
}

func (o *Observer) agentName(a store.Appended) string {
	id := a.State.AgentID
	o.mu.Lock()
	name, ok := o.agents[id]
	o.mu.Unlock()
	if !ok && o.Store != nil && id != uuid.Nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if ag, err := o.Store.GetAgent(ctx, a.TenantID, id); err == nil {
			name = ag.Name
			o.mu.Lock()
			if o.agents == nil {
				o.agents = map[uuid.UUID]string{}
			}
			o.agents[id] = name
			o.mu.Unlock()
		}
	}
	return name
}

type line struct {
	level  slog.Level
	symbol string
	tone   string // see logx.Tones
	msg    string
	detail string
	step   *events.StepState
	fields []any // structured fields for JSON consumers
}

func describe(st *events.RunState, e events.Event) (line, bool) {
	l := line{level: slog.LevelInfo, symbol: "•"}
	id := logx.ShortID(st.RunID.String())
	stepOf := func(key string) *events.StepState {
		s, _ := st.Step(key)
		return s
	}

	switch e.Type {
	case events.RunCreated:
		l.symbol, l.tone, l.msg = "○", "muted", "created"
		var p struct {
			Input json.RawMessage `json:"input"`
		}
		_ = json.Unmarshal(e.Payload, &p)
		l.detail = preview(p.Input, 60)

	case events.RunStarted:
		l.symbol, l.tone, l.msg = "▶", "info", "started"
		if len(st.Steps) > 0 {
			// Continuing after a wait or a crash: the RUN_RECOVERED /
			// "woke up" lines already tell the story.
			l.msg, l.level = "picked up", slog.LevelDebug
		}
		var p struct {
			WorkerID string `json:"worker_id"`
		}
		_ = json.Unmarshal(e.Payload, &p)
		if p.WorkerID != "" {
			l.detail = "on " + p.WorkerID
		}

	case events.RunWaiting:
		p, _ := events.Decode[events.ReasonPayload](e)
		switch {
		case strings.HasPrefix(p.Reason, "sleep:"):
			l.symbol, l.tone, l.msg = "◷", "wait", "sleeping"
			if p.Until != nil {
				l.detail = "until " + p.Until.Local().Format("15:04:05")
			}
		case p.Reason == events.WorkerError:
			l.symbol, l.tone, l.level, l.msg = "↺", "warn", slog.LevelWarn, "worker error; will try again"
			if p.Error != nil {
				l.detail = p.Error.Message
			}
			l.fields = append(l.fields, "reason", p.Reason)
		case p.Reason == events.DatabaseUnavailable:
			l.symbol, l.tone, l.level, l.msg = "↺", "warn", slog.LevelWarn, "worker lost the database; will try again"
			l.fields = append(l.fields, "reason", p.Reason)
		default:
			return l, false // retries and dispatched calls have their own line
		}

	case events.StepDispatched:
		// Said out loud: with no tool worker serving this tool the run would
		// otherwise sit quietly. A sleep is said when the run parks.
		p, _ := events.Decode[events.StepDispatchedPayload](e)
		l.step = stepOf(p.StepKey)
		if l.step == nil || p.Until != nil {
			return l, false
		}
		l.symbol, l.tone, l.msg = "⇢", "info", "sent to tool workers"

	case events.RunSuspended:
		p, _ := events.Decode[events.ReasonPayload](e)
		l.symbol, l.tone = "⏸", "wait"
		switch {
		case p.Reason == "approval_required":
			return l, false // the APPROVAL_REQUESTED line says it, with the hint
		case p.Reason == "reconciliation_required":
			l.symbol, l.tone, l.level, l.msg = "⚠", "bad", slog.LevelWarn, "needs reconciliation"
			l.detail = "see: sinuelo runs show " + id
		case strings.HasPrefix(p.Reason, "limit_exceeded:"):
			limit := strings.TrimPrefix(p.Reason, "limit_exceeded:")
			l.msg = "paused: " + limit + " reached"
			l.detail = fmt.Sprintf("continue with: sinuelo runs resume %s --%s N", id, strings.ReplaceAll(limit, "_", "-"))
		case p.Reason == events.WorkerError:
			l.symbol, l.tone, l.level, l.msg = "⚠", "bad", slog.LevelError, "paused: workers keep failing to run it"
			if p.Error != nil {
				l.detail = p.Error.Message + " · "
				l.fields = append(l.fields, "err", p.Error.Message)
			}
			l.detail += "once fixed: sinuelo runs resume " + id
		default:
			l.msg, l.detail = "suspended", p.Reason
		}
		l.fields = append(l.fields, "reason", p.Reason)

	case events.RunResumed:
		p, _ := events.Decode[events.ReasonPayload](e)
		label := map[string]string{"timer_due": "woke up", "approval_approved": "resumed after approval",
			"approval_rejected": "resumed after rejection", "reconciled": "resumed after reconciliation", "user_resumed": "resumed"}[p.Reason]
		if label == "" {
			return l, false // tool_completed / tool_failed: the step line says it
		}
		if p.Reason == "timer_due" && retrying(st) {
			return l, false // end of a retry wait: the "retrying in" line said it
		}
		l.symbol, l.tone, l.msg = "↺", "muted", label

	case events.RunRecovered:
		p, _ := events.Decode[events.RunRecoveredPayload](e)
		l.symbol, l.tone, l.level, l.msg = "↺", "warn", slog.LevelWarn, "recovered"
		l.detail = map[string]string{"lease_expired": "its worker stopped responding; another will continue",
			"worker_shutdown": "worker shut down; another will continue",
			"worker_error":    "worker hit an error; another will continue"}[p.Reason]
		if l.detail == "" {
			l.detail = p.Reason
		}
		l.fields = append(l.fields, "reason", p.Reason)

	case events.RunCompleted:
		l.symbol, l.tone, l.msg = "■", "done", "completed"
		dur := time.Duration(0)
		if st.CompletedAt != nil {
			dur = st.CompletedAt.Sub(st.CreatedAt)
		}
		steps := fmt.Sprintf("%d steps", len(st.Steps))
		if len(st.Steps) == 1 {
			steps = "1 step"
		}
		l.detail = fmt.Sprintf("%s · %s · %s", steps, money(st.CostUSD), logx.HumanDuration(dur))
		l.fields = append(l.fields, "steps", len(st.Steps), "cost_usd", st.CostUSD, "duration_ms", dur.Milliseconds())

	case events.RunFailed:
		p, _ := events.Decode[events.RunFailedPayload](e)
		l.symbol, l.tone, l.level, l.msg = "✗", "bad", slog.LevelError, "failed"
		l.detail = errText(p.Error)
		l.fields = append(l.fields, "error_code", p.Error.Code)

	case events.RunCancelRequested:
		l.symbol, l.tone, l.msg = "⊘", "muted", "cancel requested"
	case events.RunCancelled:
		l.symbol, l.tone, l.msg = "⊘", "muted", "cancelled"
	case events.RunLimitsUpdated:
		p, _ := events.Decode[events.RunLimitsUpdatedPayload](e)
		l.symbol, l.tone, l.msg, l.detail = "↺", "muted", "limits updated", limitsText(p.Limits)

	case events.StepScheduled, events.StepStarted:
		l.level = slog.LevelDebug
		p, _ := events.Decode[events.StepRefPayload](e)
		l.step = stepOf(p.StepKey)
		if l.step == nil {
			return l, false
		}
		l.symbol, l.tone, l.msg = "·", "muted", strings.ToLower(strings.TrimPrefix(string(e.Type), "STEP_"))

	case events.StepCompleted:
		p, _ := events.Decode[events.StepCompletedPayload](e)
		l.step = stepOf(p.StepKey)
		if l.step == nil {
			return l, false
		}
		l.symbol, l.tone, l.msg = "✓", "ok", "done"
		var parts []string
		if l.step.StartedAt != nil && l.step.CompletedAt != nil {
			d := l.step.CompletedAt.Sub(*l.step.StartedAt)
			parts = append(parts, logx.HumanDuration(d))
			l.fields = append(l.fields, "duration_ms", d.Milliseconds())
		}
		if u := p.Usage; u != nil {
			l.msg = "replied"
			parts = append(parts, fmt.Sprintf("%s→%s tok", tokens(u.InputTokens), tokens(u.OutputTokens)), money(u.CostUSD))
			l.fields = append(l.fields, "model", u.Model, "input_tokens", u.InputTokens, "output_tokens", u.OutputTokens,
				"cache_read_tokens", u.CacheReadTokens, "cache_write_tokens", u.CacheWriteTokens, "cost_usd", u.CostUSD)
		}
		if l.step.Attempt > 1 {
			parts = append(parts, fmt.Sprintf("attempt %d", l.step.Attempt))
		}
		l.detail = strings.Join(parts, " · ")

	case events.StepFailed:
		p, _ := events.Decode[events.StepFailedPayload](e)
		l.step = stepOf(p.StepKey)
		if l.step == nil {
			return l, false
		}
		l.symbol, l.tone, l.level, l.msg = "✗", "warn", slog.LevelWarn, "failed"
		if p.Error.Code == "approval_rejected" {
			l.msg = "rejected"
		}
		l.detail = errText(p.Error)
		l.fields = append(l.fields, "error_code", p.Error.Code)

	case events.StepRetryScheduled:
		p, _ := events.Decode[events.StepRetryScheduledPayload](e)
		l.step = stepOf(p.StepKey)
		if l.step == nil {
			return l, false
		}
		wait := time.Until(p.RetryAt)
		l.symbol, l.tone, l.msg = "↻", "warn", "retrying in "+logx.HumanDuration(max(wait, 0))
		l.detail = fmt.Sprintf("attempt %d failed: %s", l.step.Attempt, errText(p.Error))
		l.fields = append(l.fields, "attempt", l.step.Attempt, "retry_at", p.RetryAt, "error_code", p.Error.Code)

	case events.StepUnknown:
		p, _ := events.Decode[events.StepRefPayload](e)
		l.step = stepOf(p.StepKey)
		if l.step == nil {
			return l, false
		}
		l.symbol, l.tone, l.level, l.msg = "⚠", "bad", slog.LevelWarn, "outcome unknown"
		l.detail = "not retried (not idempotent)"
		if p.Reason != "" {
			l.detail += ": " + p.Reason
		}

	case events.StepRequeued:
		p, _ := events.Decode[events.StepRefPayload](e)
		l.step = stepOf(p.StepKey)
		if l.step == nil {
			return l, false
		}
		l.symbol, l.tone, l.msg, l.detail = "↺", "muted", "will run again", p.Reason
		if strings.HasPrefix(p.Reason, "retry") {
			l.level = slog.LevelDebug // part of a retry already announced
		} else if p.Reason == "reconciled_retry" {
			l.detail = "after reconciliation"
		} else {
			l.detail = "was interrupted; safe to repeat (idempotent)"
		}

	case events.ApprovalRequested:
		p, _ := events.Decode[events.ApprovalRequestedPayload](e)
		l.step = stepOf(p.StepKey)
		l.symbol, l.tone, l.msg = "⏸", "wait", "needs approval"
		l.detail = fmt.Sprintf("sinuelo approvals approve %s", logx.ShortID(p.ApprovalID.String()))
		l.fields = append(l.fields, "approval_id", p.ApprovalID.String())

	case events.ApprovalDecided:
		p, _ := events.Decode[events.ApprovalDecidedPayload](e)
		l.step = stepOf(p.StepKey)
		l.symbol, l.tone, l.msg = "✓", "ok", "approved"
		if p.Decision == events.ApprovalRejected {
			l.symbol, l.tone, l.msg = "✗", "warn", "rejected"
		}
		if p.DecidedBy != "" {
			l.msg += " by " + p.DecidedBy
		}
		l.detail = p.Comment

	default:
		return l, false
	}
	return l, true
}

func retrying(st *events.RunState) bool {
	for _, s := range st.Steps {
		if s.Status == "RETRYING" || (s.Status == "READY" && s.Attempt > 0) {
			return true
		}
	}
	return false
}

// stepLabel names a step for people: "model #1", "create_refund #2".
func stepLabel(s *events.StepState) string {
	name := s.Name
	if s.Type == "LLM_CALL" || name == "" {
		name = "model"
	}
	return fmt.Sprintf("%s #%d", name, s.Sequence)
}

func preview(raw json.RawMessage, n int) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		if s, ok := m["message"].(string); ok {
			raw, _ = json.Marshal(s)
		}
	}
	s := string(raw)
	var str string
	if json.Unmarshal(raw, &str) == nil {
		s = fmt.Sprintf("%q", str)
	}
	if r := []rune(s); len(r) > n {
		s = string(r[:n-1]) + "…"
	}
	return s
}

func errText(e events.ErrorInfo) string {
	msg := e.Message
	if r := []rune(msg); len(r) > 120 {
		msg = string(r[:119]) + "…"
	}
	if e.Code != "" && !strings.Contains(msg, e.Code) {
		return e.Code + ": " + msg
	}
	return msg
}

func money(usd float64) string {
	switch {
	case usd == 0:
		return "$0"
	case usd < 0.01:
		return fmt.Sprintf("$%.4f", usd)
	}
	return fmt.Sprintf("$%.2f", usd)
}

func tokens(n int) string {
	if n >= 10_000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprint(n)
}

func limitsText(l events.Limits) string {
	var p []string
	if l.MaxSteps != nil {
		p = append(p, fmt.Sprintf("max_steps=%d", *l.MaxSteps))
	}
	if l.MaxCost != nil {
		p = append(p, fmt.Sprintf("max_cost=%s", money(*l.MaxCost)))
	}
	if l.MaxDurationSeconds != nil {
		p = append(p, fmt.Sprintf("max_duration=%s", logx.HumanDuration(time.Duration(*l.MaxDurationSeconds)*time.Second)))
	}
	return strings.Join(p, " ")
}
