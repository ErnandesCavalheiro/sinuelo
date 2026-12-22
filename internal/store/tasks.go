package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/llm"
	"github.com/ErnandesCavalheiro/sinuelo/internal/retry"
)

// NewTask dispatches a tool step to external tool workers.
type NewTask struct {
	StepKey        string
	Queue          string
	Tool           string
	Input          json.RawMessage
	IdempotencyKey string
	Idempotent     bool
	Retry          retry.Policy
}

// AppendWithTasks appends evs and inserts the tasks in one transaction, so a
// dispatched tool call is never lost or duplicated. known is as in
// AppendEventsFrom. then, if not nil, adds events decided on the resulting
// state while the run is still locked.
func (s *Store) AppendWithTasks(ctx context.Context, tenantID, runID uuid.UUID, fencingToken *int64, known *events.RunState, evs []events.Event, tasks []NewTask, then func(*events.RunState) []events.Event) (*events.RunState, error) {
	var state *events.RunState
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var follow []func(*events.RunState) []events.Event
		if then != nil {
			follow = append(follow, then)
		}
		var err error
		if state, err = s.appendTx(ctx, tx, tenantID, runID, fencingToken, known, evs, follow...); err != nil {
			return err
		}
		for _, t := range tasks {
			policy, _ := json.Marshal(t.Retry)
			if _, err := tx.Exec(ctx, `
				INSERT INTO tasks (id, tenant_id, run_id, step_key, queue, tool, input, idempotency_key, idempotent, retry_policy, status, agent)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'PENDING',
					(SELECT a.name FROM runs r JOIN agents a ON a.id = r.agent_id WHERE r.id = $3))`,
				newID(), tenantID, runID, t.StepKey, t.Queue, t.Tool, t.Input, t.IdempotencyKey, t.Idempotent, policy); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return state, nil
}

// Task is what a tool worker receives.
type Task struct {
	ID             uuid.UUID       `json:"id"`
	RunID          uuid.UUID       `json:"run_id"`
	Agent          string          `json:"agent"`
	StepKey        string          `json:"step_key"`
	Queue          string          `json:"queue"`
	Tool           string          `json:"tool"`
	Input          json.RawMessage `json:"input"`
	IdempotencyKey string          `json:"idempotency_key"`
	Attempt        int             `json:"attempt"`
	FencingToken   int64           `json:"fencing_token"`
	LeaseExpiresAt time.Time       `json:"lease_expires_at"`
}

// AgentTool is one tool of one agent that a tool worker can run.
type AgentTool struct {
	Agent string `json:"agent"`
	Tool  string `json:"tool"`
}

// ClaimTask leases the oldest due task for one of the (agent, tool) pairs
// the worker serves. Tool names alone are not enough: two agents may each
// have a tool called `close_account` with different code.
func (s *Store) ClaimTask(ctx context.Context, tenantID uuid.UUID, workerID string, queues []string, serves []AgentTool, leaseFor time.Duration) (*Task, error) {
	tasks, err := s.ClaimTasks(ctx, tenantID, workerID, queues, serves, leaseFor, 1)
	if err != nil || len(tasks) == 0 {
		return nil, err
	}
	return &tasks[0], nil
}

// ClaimTasks leases up to max due tasks in one transaction, oldest first. A
// tool worker asks for as many as it has free slots: each lease starts now,
// so a task must not sit in a worker waiting for a slot.
func (s *Store) ClaimTasks(ctx context.Context, tenantID uuid.UUID, workerID string, queues []string, serves []AgentTool, leaseFor time.Duration, max int) ([]Task, error) {
	agents, tools := make([]string, len(serves)), make([]string, len(serves))
	for i, at := range serves {
		agents[i], tools[i] = at.Agent, at.Tool
	}
	var out []Task
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		out = out[:0]
		rows, err := tx.Query(ctx, `
			SELECT id, run_id, agent, step_key, queue, tool, input, idempotency_key, attempt, needs_start FROM tasks
			WHERE tenant_id = $1 AND status = 'PENDING' AND available_at <= NOW()
				AND queue = ANY($2) AND (agent, tool) IN (SELECT * FROM unnest($3::text[], $4::text[]))
			ORDER BY available_at, id
			FOR UPDATE SKIP LOCKED
			LIMIT $5`, tenantID, queues, agents, tools, max)
		if err != nil {
			return err
		}
		var needsStart []bool
		for rows.Next() {
			var t Task
			var ns bool
			if err := rows.Scan(&t.ID, &t.RunID, &t.Agent, &t.StepKey, &t.Queue, &t.Tool, &t.Input, &t.IdempotencyKey, &t.Attempt, &ns); err != nil {
				rows.Close()
				return err
			}
			out = append(out, t)
			needsStart = append(needsStart, ns)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		// A retry is journaled, which needs the run's row. Locks go run first,
		// then task, so here the run is only taken if free: otherwise the task
		// is left for the next poll.
		claimable := out[:0]
		var starts []bool
		for i, t := range out {
			if needsStart[i] {
				var id uuid.UUID
				err := tx.QueryRow(ctx, `SELECT id FROM runs WHERE id = $1 FOR UPDATE SKIP LOCKED`, t.RunID).Scan(&id)
				if errors.Is(err, pgx.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
			}
			claimable = append(claimable, t)
			starts = append(starts, needsStart[i])
		}
		out, needsStart = claimable, starts
		for i := range out {
			t := &out[i]
			err := tx.QueryRow(ctx, `
				UPDATE tasks SET status = 'RUNNING', needs_start = FALSE, lease_owner = $2,
					lease_expires_at = NOW() + $3 * INTERVAL '1 millisecond', fencing_token = fencing_token + 1, updated_at = NOW()
				WHERE id = $1 RETURNING fencing_token, lease_expires_at`,
				t.ID, workerID, leaseFor.Milliseconds()).Scan(&t.FencingToken, &t.LeaseExpiresAt)
			if err != nil {
				return err
			}
			if needsStart[i] { // a retry: journal the new attempt
				ev := events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: t.StepKey})
				if _, err := s.appendTx(ctx, tx, tenantID, t.RunID, nil, nil, []events.Event{ev}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return out, err
}

type taskRow struct {
	ID, TenantID, RunID uuid.UUID
	StepKey             string
	Status              string
	Attempt             int
	Idempotent          bool
	Retry               retry.Policy
	Token               int64
}

// lockTask locks the task's run and then the task (the order every writer
// takes them in) and checks the worker still owns it.
func lockTask(ctx context.Context, tx pgx.Tx, tenantID, taskID uuid.UUID, token int64) (taskRow, error) {
	var t taskRow
	var policy json.RawMessage
	var runID uuid.UUID
	err := tx.QueryRow(ctx, `SELECT r.id FROM tasks t JOIN runs r ON r.id = t.run_id
		WHERE t.tenant_id = $1 AND t.id = $2 FOR UPDATE OF r`, tenantID, taskID).Scan(&runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	err = tx.QueryRow(ctx, `
		SELECT id, tenant_id, run_id, step_key, status, attempt, idempotent, retry_policy, fencing_token
		FROM tasks WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, taskID).
		Scan(&t.ID, &t.TenantID, &t.RunID, &t.StepKey, &t.Status, &t.Attempt, &t.Idempotent, &policy, &t.Token)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	_ = json.Unmarshal(policy, &t.Retry)
	if t.Status != "RUNNING" || t.Token != token {
		return t, ErrLeaseLost
	}
	return t, nil
}

func (s *Store) HeartbeatTask(ctx context.Context, tenantID, taskID uuid.UUID, token int64, leaseFor time.Duration) (time.Time, error) {
	var exp time.Time
	err := s.Pool.QueryRow(ctx, `
		UPDATE tasks SET lease_expires_at = NOW() + $4 * INTERVAL '1 millisecond', updated_at = NOW()
		WHERE tenant_id = $1 AND id = $2 AND fencing_token = $3 AND status = 'RUNNING'
		RETURNING lease_expires_at`, tenantID, taskID, token, leaseFor.Milliseconds()).Scan(&exp)
	if errors.Is(err, pgx.ErrNoRows) {
		return exp, ErrLeaseLost
	}
	return exp, err
}

// runActive locks the run and reports whether it can still take step events.
func runActive(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (bool, error) {
	var status domain.RunStatus
	if err := tx.QueryRow(ctx, `SELECT status FROM runs WHERE id = $1 FOR UPDATE`, runID).Scan(&status); err != nil {
		return false, err
	}
	return !status.Terminal(), nil
}

// CompleteTask records the tool result and wakes the run.
func (s *Store) CompleteTask(ctx context.Context, tenantID, taskID uuid.UUID, token int64, output json.RawMessage) error {
	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		t, err := lockTask(ctx, tx, tenantID, taskID, token)
		if err != nil {
			return err
		}
		if active, err := runActive(ctx, tx, t.RunID); err != nil || !active {
			if err == nil {
				err = fmt.Errorf("%w: run already finished", ErrConflict)
				_, _ = tx.Exec(ctx, `UPDATE tasks SET status = 'CANCELLED', updated_at = NOW() WHERE id = $1`, t.ID)
			}
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks SET status = 'COMPLETED', lease_owner = NULL, updated_at = NOW() WHERE id = $1`, t.ID); err != nil {
			return err
		}
		_, err = s.appendTx(ctx, tx, tenantID, t.RunID, nil, nil, []events.Event{
			events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: t.StepKey, Output: output}),
		}, wake("tool_completed"))
		return err
	})
}

// TaskFailure classes, as reported by tool workers (D5).
type TaskFailure string

const (
	TaskPermanent    TaskFailure = "permanent"     // tool rejected the call; returned to the model
	TaskNotProcessed TaskFailure = "not_processed" // certainly had no effect; safe to retry
	TaskAmbiguous    TaskFailure = "ambiguous"     // may have taken effect
)

func (s *Store) FailTask(ctx context.Context, tenantID, taskID uuid.UUID, token int64, kind TaskFailure, info events.ErrorInfo, retryAfter time.Duration) error {
	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		t, err := lockTask(ctx, tx, tenantID, taskID, token)
		if err != nil {
			return err
		}
		return s.failTaskTx(ctx, tx, t, kind, info, retryAfter)
	})
}

func (s *Store) failTaskTx(ctx context.Context, tx pgx.Tx, t taskRow, kind TaskFailure, info events.ErrorInfo, retryAfter time.Duration) error {
	if active, err := runActive(ctx, tx, t.RunID); err != nil || !active {
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE tasks SET status = 'CANCELLED', updated_at = NOW() WHERE id = $1`, t.ID)
		}
		return err
	}
	retryable := kind == TaskNotProcessed || (kind == TaskAmbiguous && t.Idempotent)
	info.Retryable = retryable

	var evs []events.Event
	switch {
	case kind == TaskAmbiguous && !t.Idempotent:
		evs = []events.Event{events.MustNew(events.StepUnknown, events.StepRefPayload{StepKey: t.StepKey, Reason: info.Message})}
		_, err := tx.Exec(ctx, `UPDATE tasks SET status = 'FAILED', lease_owner = NULL, updated_at = NOW() WHERE id = $1`, t.ID)
		if err != nil {
			return err
		}
	case retryable && !t.Retry.Exhausted(t.Attempt):
		delay := t.Retry.Delay(t.Attempt, retryAfter)
		retryAt := time.Now().Add(delay).UTC()
		evs = []events.Event{events.MustNew(events.StepRetryScheduled, events.StepRetryScheduledPayload{
			StepKey: t.StepKey, RetryAt: retryAt, Error: info})}
		_, err := tx.Exec(ctx, `
			UPDATE tasks SET status = 'PENDING', attempt = attempt + 1, needs_start = TRUE, lease_owner = NULL,
				available_at = NOW() + $2 * INTERVAL '1 millisecond', updated_at = NOW()
			WHERE id = $1`, t.ID, delay.Milliseconds())
		if err != nil {
			return err
		}
	default:
		evs = []events.Event{events.MustNew(events.StepFailed, events.StepFailedPayload{StepKey: t.StepKey, Error: info})}
		_, err := tx.Exec(ctx, `UPDATE tasks SET status = 'FAILED', lease_owner = NULL, updated_at = NOW() WHERE id = $1`, t.ID)
		if err != nil {
			return err
		}
	}
	_, err := s.appendTx(ctx, tx, t.TenantID, t.RunID, nil, nil, evs, wake("tool_failed"))
	return err
}

// wake is what a writer other than the lease holder appends after recording
// what happened to one call: the run is resumed once something can be done
// with it, and only then. It runs under the run's row lock on the latest
// state, so of two calls ending together exactly one sees the last one end.
// A running or queued run needs nothing: its worker will read the events.
func wake(reason string) func(*events.RunState) []events.Event {
	return func(s *events.RunState) []events.Event {
		if s.Status != domain.RunWaiting && s.Status != domain.RunSuspended {
			return nil
		}
		if s.ParkedByWorker() {
			return nil // the backoff or a person resumes it, not a call that ended
		}
		rest := s.Resting()
		switch {
		case rest == nil:
		case s.Status == domain.RunWaiting && rest.Status == domain.RunWaiting:
			return nil
		case s.Status == domain.RunWaiting:
			return []events.Event{events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: rest.Reason})}
		case rest.Status == domain.RunSuspended && rest.Reason == s.SuspendReason:
			return nil
		}
		return []events.Event{events.MustNew(events.RunResumed, events.ReasonPayload{Reason: reason})}
	}
}

// reapTasks treats tasks whose worker stopped heartbeating as ambiguous failures.
func (s *Store) reapTasks(ctx context.Context, tx pgx.Tx, batch int, stats *RecoverStats) error {
	rows, err := tx.Query(ctx, `
		SELECT id, run_id FROM tasks
		WHERE status = 'RUNNING' AND lease_expires_at < NOW()
		ORDER BY lease_expires_at LIMIT $1`, batch)
	if err != nil {
		return err
	}
	candidates, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]uuid.UUID, error) {
		var p [2]uuid.UUID
		err := r.Scan(&p[0], &p[1])
		return p, err
	})
	if err != nil {
		return err
	}
	for _, c := range candidates {
		// Run first, then task, and neither waited for: a busy one is left
		// for the next pass.
		var id uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM runs WHERE id = $1 FOR UPDATE SKIP LOCKED`, c[1]).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		var t taskRow
		var policy json.RawMessage
		err = tx.QueryRow(ctx, `
			SELECT id, tenant_id, run_id, step_key, status, attempt, idempotent, retry_policy, fencing_token FROM tasks
			WHERE id = $1 AND status = 'RUNNING' AND lease_expires_at < NOW() FOR UPDATE SKIP LOCKED`, c[0]).
			Scan(&t.ID, &t.TenantID, &t.RunID, &t.StepKey, &t.Status, &t.Attempt, &t.Idempotent, &policy, &t.Token)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		_ = json.Unmarshal(policy, &t.Retry)
		info := events.ErrorInfo{Code: "tool_worker_lost", Message: "tool worker stopped responding during the call"}
		ok, err := stats.tryRun(ctx, tx, t.RunID, t.ID,
			`UPDATE tasks SET lease_expires_at = NOW() + $2 * INTERVAL '1 millisecond' WHERE id = $1`,
			func(tx pgx.Tx) error { return s.failTaskTx(ctx, tx, t, TaskAmbiguous, info, 0) })
		if err != nil {
			return err
		}
		if ok {
			stats.TasksExpired++
		}
	}
	return nil
}

// ---- Approvals ----

type Approval struct {
	ID        uuid.UUID       `json:"id"`
	RunID     uuid.UUID       `json:"run_id"`
	StepKey   string          `json:"step_key"`
	Tool      string          `json:"tool"`
	Input     json.RawMessage `json:"input,omitempty"`
	Status    string          `json:"status"`
	Comment   *string         `json:"comment,omitempty"`
	DecidedBy *string         `json:"decided_by,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	DecidedAt *time.Time      `json:"decided_at,omitempty"`
}

func (s *Store) ListApprovals(ctx context.Context, tenantID uuid.UUID, status string, runID uuid.UUID, limit int) ([]Approval, error) {
	q := `SELECT id, run_id, step_key, tool, input, status, comment, decided_by, created_at, decided_at
		FROM approvals WHERE tenant_id = $1`
	args := []any{tenantID}
	if status != "" {
		args = append(args, strings.ToUpper(status))
		q += fmt.Sprintf(" AND status = $%d", len(args))
	}
	if runID != uuid.Nil {
		args = append(args, runID)
		q += fmt.Sprintf(" AND run_id = $%d", len(args))
	}
	args = append(args, limit)
	q += fmt.Sprintf(" ORDER BY created_at LIMIT $%d", len(args))
	rows, err := s.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Approval, error) {
		var a Approval
		err := r.Scan(&a.ID, &a.RunID, &a.StepKey, &a.Tool, &a.Input, &a.Status, &a.Comment, &a.DecidedBy, &a.CreatedAt, &a.DecidedAt)
		return a, err
	})
}

// DecideApproval records a human decision and wakes the run.
func (s *Store) DecideApproval(ctx context.Context, tenantID, runID, approvalID uuid.UUID, approve bool, comment, by string) error {
	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var stepKey, status string
		err := tx.QueryRow(ctx, `SELECT step_key, status FROM approvals WHERE tenant_id = $1 AND run_id = $2 AND id = $3`,
			tenantID, runID, approvalID).Scan(&stepKey, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != events.ApprovalPending {
			return fmt.Errorf("%w: approval is %s", ErrConflict, status)
		}
		decision := events.ApprovalRejected
		if approve {
			decision = events.ApprovalApproved
		}
		_, err = s.appendTx(ctx, tx, tenantID, runID, nil, nil, []events.Event{
			events.MustNew(events.ApprovalDecided, events.ApprovalDecidedPayload{
				ApprovalID: approvalID, StepKey: stepKey, Decision: decision, Comment: comment, DecidedBy: by}),
		}, wake("approval_"+strings.ToLower(decision)))
		return err
	})
}

// ---- Reconciliation & resume ----

type ReconcileOutcome string

const (
	ReconcileCompleted ReconcileOutcome = "completed" // it happened; output is the result
	ReconcileFailed    ReconcileOutcome = "failed"    // it did not happen; tell the model
	ReconcileRetry     ReconcileOutcome = "retry"     // it did not happen; run it again
)

// Reconcile resolves a step left UNKNOWN; the run resumes once it has
// something to do.
func (s *Store) Reconcile(ctx context.Context, tenantID, runID uuid.UUID, stepKey string, outcome ReconcileOutcome, output json.RawMessage, message string) (*events.RunState, error) {
	var state *events.RunState
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		cur, err := rebuildTx(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		step, ok := cur.Step(stepKey)
		if !ok {
			return ErrNotFound
		}
		if step.Status != domain.StepUnknown {
			return fmt.Errorf("%w: step is %s, not UNKNOWN", ErrConflict, step.Status)
		}
		var evs []events.Event
		switch outcome {
		case ReconcileCompleted:
			if len(output) == 0 {
				output = json.RawMessage(`null`)
			}
			evs = append(evs, events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: stepKey, Output: output}))
		case ReconcileFailed:
			if message == "" {
				message = "the operation did not take effect"
			}
			evs = append(evs, events.MustNew(events.StepFailed, events.StepFailedPayload{StepKey: stepKey,
				Error: events.ErrorInfo{Code: "reconciled_failed", Message: message}}))
		case ReconcileRetry:
			evs = append(evs, events.MustNew(events.StepRequeued, events.StepRefPayload{StepKey: stepKey, Reason: "reconciled_retry"}))
		default:
			return fmt.Errorf("%w: outcome must be completed, failed or retry", ErrConflict)
		}
		state, err = s.appendTx(ctx, tx, tenantID, runID, nil, cur, evs, wake("reconciled"))
		return err
	})
	return state, err
}

// Resume continues a run suspended by a limit, optionally with new limits, or
// by repeated worker errors.
func (s *Store) Resume(ctx context.Context, tenantID, runID uuid.UUID, limits *events.Limits) (*events.RunState, error) {
	var state *events.RunState
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		cur, err := rebuildTx(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		if cur.Status != domain.RunSuspended {
			return fmt.Errorf("%w: run is %s", ErrConflict, cur.Status)
		}
		switch {
		case strings.HasPrefix(cur.SuspendReason, "limit_exceeded"):
		case cur.SuspendReason == "approval_required":
			return fmt.Errorf("%w: run is waiting for an approval; decide it instead", ErrConflict)
		case cur.SuspendReason == "reconciliation_required":
			return fmt.Errorf("%w: run has steps in UNKNOWN; reconcile them instead", ErrConflict)
		}
		var evs []events.Event
		if limits != nil && limits.MaxCost != nil {
			var snapshot json.RawMessage
			if err := tx.QueryRow(ctx, `SELECT agent_snapshot FROM runs WHERE id = $1`, runID).Scan(&snapshot); err != nil {
				return err
			}
			if err := llm.CheckCostLimit(snapshot); err != nil {
				return err
			}
		}
		if limits != nil {
			merged := cur.Limits
			if limits.MaxSteps != nil {
				merged.MaxSteps = limits.MaxSteps
			}
			if limits.MaxCost != nil {
				merged.MaxCost = limits.MaxCost
			}
			if limits.MaxDurationSeconds != nil {
				merged.MaxDurationSeconds = limits.MaxDurationSeconds
			}
			evs = append(evs, events.MustNew(events.RunLimitsUpdated, events.RunLimitsUpdatedPayload{Limits: merged}))
		}
		evs = append(evs, events.MustNew(events.RunResumed, events.ReasonPayload{Reason: "user_resumed"}))
		state, err = s.appendTx(ctx, tx, tenantID, runID, nil, cur, evs)
		return err
	})
	return state, err
}

func rebuildTx(ctx context.Context, tx pgx.Tx, tenantID, runID uuid.UUID) (*events.RunState, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM runs WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, runID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	evs, err := loadEvents(ctx, tx, tenantID, runID, 0, 0)
	if err != nil {
		return nil, err
	}
	return events.Reduce(runID, evs)
}

// ---- Conversations ----

// SendMessage adds the next user message to a conversation that is waiting
// for one, and puts the run back in the queue. A retried request after a
// success gets a conflict, never a duplicate message.
func (s *Store) SendMessage(ctx context.Context, tenantID, runID uuid.UUID, text, from string) error {
	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		cur, err := rebuildTx(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		switch {
		case cur.Status.Terminal():
			return fmt.Errorf("%w: the conversation is over (run is %s)", ErrConflict, cur.Status)
		case cur.ConversationEnded:
			return fmt.Errorf("%w: the conversation was ended", ErrConflict)
		case cur.Status != domain.RunWaiting || cur.SuspendReason != events.WaitingForMessage:
			return fmt.Errorf("%w: the agent is not waiting for a message (run is %s); send it after the agent replies (AGENT_REPLIED), and only to agents with \"conversation\": true", ErrConflict, cur.Status)
		}
		_, err = s.appendTx(ctx, tx, tenantID, runID, nil, cur, []events.Event{
			events.MustNew(events.MessageReceived, events.MessageReceivedPayload{Text: text, From: from}),
			events.MustNew(events.RunResumed, events.ReasonPayload{Reason: "message"}),
		})
		return err
	})
}

// EndConversation completes the run after the agent's current reply. A
// conversation waiting for a message completes right away.
func (s *Store) EndConversation(ctx context.Context, tenantID, runID uuid.UUID) error {
	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		cur, err := rebuildTx(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		if cur.Status.Terminal() {
			return fmt.Errorf("%w: run is %s", ErrConflict, cur.Status)
		}
		if cur.ConversationEnded {
			return nil
		}
		evs := []events.Event{events.MustNew(events.ConversationEnded, events.ReasonPayload{})}
		if cur.Status == domain.RunWaiting && cur.SuspendReason == events.WaitingForMessage {
			evs = append(evs, events.MustNew(events.RunResumed, events.ReasonPayload{Reason: "conversation_ended"}))
		}
		_, err = s.appendTx(ctx, tx, tenantID, runID, nil, cur, evs)
		return err
	})
}
