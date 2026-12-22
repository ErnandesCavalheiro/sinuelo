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

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/retry"
)

// ErrRunUnusable is returned by ClaimRun when the next run's journal cannot be
// replayed. That run was put aside for a while, so the caller can claim again
// at once.
var ErrRunUnusable = errors.New("run put aside: its journal cannot be replayed")

// unusableRetry is how long a run whose journal cannot be replayed is put
// aside. Nothing can be appended to such a journal, not even a count of the
// attempts, so the delay is fixed. It is looked at again because a newer
// version may be able to read it: an old worker meets events it does not know
// during a rolling upgrade.
const unusableRetry = time.Minute

// Lease is a worker's exclusive, time-bound right to execute a run.
// Token is the fencing token: every write must present it (D4).
type Lease struct {
	RunID     uuid.UUID
	TenantID  uuid.UUID
	WorkerID  string
	Token     int64
	ExpiresAt time.Time
	// State is the run as of the claim, so the worker doesn't replay the
	// journal a second time. It may be behind by the time it is used.
	State *events.RunState
}

// ClaimRun atomically picks the oldest claimable run (by creation, not by
// when it became claimable: a run resuming after a tool, an approval or a
// sleep keeps its place ahead of runs created since, so work in progress
// finishes before new work starts), takes a lease on it with
// a fresh fencing token and appends RUN_STARTED. Returns nil when idle, and
// ErrRunUnusable when it had to put a run aside.
func (s *Store) ClaimRun(ctx context.Context, workerID string, leaseFor time.Duration) (*Lease, error) {
	var lease *Lease
	var runID uuid.UUID
	var token int64 // before the claim
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var tenantID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT id, tenant_id, fencing_token FROM runs
			WHERE status = 'PENDING' AND available_at <= NOW()
			ORDER BY created_at, id
			FOR UPDATE SKIP LOCKED
			LIMIT 1`).Scan(&runID, &tenantID, &token)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		l := Lease{RunID: runID, TenantID: tenantID, WorkerID: workerID}
		err = tx.QueryRow(ctx, `
			UPDATE runs SET fencing_token = fencing_token + 1, lease_owner = $2,
				lease_expires_at = NOW() + $3 * INTERVAL '1 millisecond'
			WHERE id = $1
			RETURNING fencing_token, lease_expires_at`,
			runID, workerID, leaseFor.Milliseconds()).Scan(&l.Token, &l.ExpiresAt)
		if err != nil {
			return err
		}
		ev := events.MustNew(events.RunStarted, events.RunStartedPayload{WorkerID: workerID, FencingToken: l.Token})
		if l.State, err = s.appendTx(ctx, tx, tenantID, runID, &l.Token, nil, []events.Event{ev}); err != nil {
			return err
		}
		lease = &l
		return nil
	})
	if errors.Is(err, events.ErrInvalidEvent) {
		// The claim rolled back, which leaves this run the oldest claimable
		// one: without this, no worker would ever get past it.
		if _, derr := s.Pool.Exec(ctx, `
			UPDATE runs SET available_at = NOW() + $3 * INTERVAL '1 millisecond'
			WHERE id = $1 AND fencing_token = $2 AND status = 'PENDING'`,
			runID, token, unusableRetry.Milliseconds()); derr != nil {
			return nil, derr
		}
		return nil, fmt.Errorf("%w: run %s: %w", ErrRunUnusable, runID, err)
	}
	return lease, err
}

// RenewLease extends the lease. It fails with ErrLeaseLost once another
// worker has taken over or the run left RUNNING. cancelRequested reports a
// pending user cancellation (D9).
func (s *Store) RenewLease(ctx context.Context, l *Lease, leaseFor time.Duration) (cancelRequested bool, err error) {
	err = s.Pool.QueryRow(ctx, `
		UPDATE runs SET lease_expires_at = NOW() + $4 * INTERVAL '1 millisecond'
		WHERE id = $1 AND fencing_token = $2 AND lease_owner = $3 AND status = 'RUNNING'
		RETURNING lease_expires_at, cancel_requested_at IS NOT NULL`,
		l.RunID, l.Token, l.WorkerID, leaseFor.Milliseconds()).Scan(&l.ExpiresAt, &cancelRequested)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrLeaseLost
	}
	return cancelRequested, err
}

// ReleaseRun gives a run back to the queue (graceful shutdown). The fencing
// token is bumped so the releasing worker can no longer write.
func (s *Store) ReleaseRun(ctx context.Context, l *Lease, reason string) error {
	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE runs SET fencing_token = fencing_token + 1
			WHERE id = $1 AND fencing_token = $2 AND status = 'RUNNING'`, l.RunID, l.Token)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLeaseLost
		}
		ev := events.MustNew(events.RunRecovered, events.RunRecoveredPayload{
			PreviousWorker: l.WorkerID, FencingToken: l.Token, Reason: reason,
		})
		_, err = s.appendTx(ctx, tx, l.TenantID, l.RunID, nil, nil, []events.Event{ev})
		return err
	})
}

// ParkFailedRun ends a lease after an unexpected error (cause) from executing
// the run. The run waits with exponential backoff and, once p's attempts are
// used up without progress, is suspended for a person to look at. Attempts
// are counted from the journal. Losing the database parks the run for the
// first delay and does not count.
func (s *Store) ParkFailedRun(ctx context.Context, l *Lease, cause error, p retry.Policy) error {
	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE runs SET fencing_token = fencing_token + 1
			WHERE id = $1 AND fencing_token = $2 AND status = 'RUNNING'`, l.RunID, l.Token)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLeaseLost
		}
		cur, err := rebuildTx(ctx, tx, l.TenantID, l.RunID)
		if err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return err
		}
		_, err = s.appendTx(ctx, tx, l.TenantID, l.RunID, nil, cur, []events.Event{parkEvent(cur, cause, p, now.UTC())})
		return err
	})
}

func parkEvent(cur *events.RunState, cause error, p retry.Policy, now time.Time) events.Event {
	if cur.CancelRequested {
		// The worker failed before it could act on the request.
		return events.MustNew(events.RunCancelled, events.ReasonPayload{Reason: "user_requested"})
	}
	if Unavailable(cause) {
		until := now.Add(p.Delay(1, 0))
		return events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: events.DatabaseUnavailable, Until: &until})
	}
	info := &events.ErrorInfo{Code: events.WorkerError, Message: journalText(cause.Error())}
	attempt := cur.WorkerErrors + 1
	if p.Exhausted(attempt) {
		return events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: events.WorkerError, Error: info})
	}
	until := now.Add(p.Delay(attempt, 0))
	return events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: events.WorkerError, Until: &until, Error: info})
}

// journalText makes an error message safe to store: jsonb refuses NUL, and a
// message that quotes a payload can be long.
func journalText(s string) string {
	const limit = 1000
	s = strings.ReplaceAll(s, "\x00", "")
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strings.ToValidUTF8(s, "")
}

// RecoverStats reports what one reaper pass did.
type RecoverStats struct {
	Recovered    int
	Resumed      int
	TasksExpired int
	// Unusable are errors of runs whose journal cannot be replayed. They were
	// put aside, so that they do not hold back the others.
	Unusable []error
}

// tryRun runs fn, which appends to one run's journal, in a savepoint. If the
// journal refuses the events only fn is undone, and onUnusable (which takes
// the id and a delay in milliseconds) puts the row aside.
func (r *RecoverStats) tryRun(ctx context.Context, tx pgx.Tx, runID, rowID uuid.UUID, onUnusable string, fn func(pgx.Tx) error) (ok bool, err error) {
	err = pgx.BeginFunc(ctx, tx, fn)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, events.ErrInvalidEvent) {
		return false, err
	}
	r.Unusable = append(r.Unusable, fmt.Errorf("run %s: %w", runID, err))
	_, err = tx.Exec(ctx, onUnusable, rowID, unusableRetry.Milliseconds())
	return false, err
}

// Reap returns runs with expired leases to the queue (bumping their fencing
// token, which fences off the previous owner) and resumes WAITING runs whose
// timer is due.
func (s *Store) Reap(ctx context.Context, batch int) (RecoverStats, error) {
	var stats RecoverStats
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		type expired struct {
			RunID, TenantID uuid.UUID
			Owner           *string
			Token           int64
		}
		rows, err := tx.Query(ctx, `
			SELECT id, tenant_id, lease_owner, fencing_token FROM runs
			WHERE status = 'RUNNING' AND lease_expires_at < NOW()
			ORDER BY lease_expires_at
			LIMIT $1
			FOR UPDATE SKIP LOCKED`, batch)
		if err != nil {
			return err
		}
		exp, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (expired, error) {
			var e expired
			err := r.Scan(&e.RunID, &e.TenantID, &e.Owner, &e.Token)
			return e, err
		})
		if err != nil {
			return err
		}
		for _, e := range exp {
			owner := ""
			if e.Owner != nil {
				owner = *e.Owner
			}
			ev := events.MustNew(events.RunRecovered, events.RunRecoveredPayload{
				PreviousWorker: owner, FencingToken: e.Token, Reason: "lease_expired",
			})
			ok, err := stats.tryRun(ctx, tx, e.RunID, e.RunID,
				`UPDATE runs SET lease_expires_at = NOW() + $2 * INTERVAL '1 millisecond' WHERE id = $1`,
				func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE runs SET fencing_token = fencing_token + 1 WHERE id = $1`, e.RunID); err != nil {
						return err
					}
					_, err := s.appendTx(ctx, tx, e.TenantID, e.RunID, nil, nil, []events.Event{ev})
					return err
				})
			if err != nil {
				return err
			}
			if ok {
				stats.Recovered++
			}
		}

		rows, err = tx.Query(ctx, `
			SELECT id, tenant_id FROM runs
			WHERE status = 'WAITING' AND available_at <= NOW()
			LIMIT $1
			FOR UPDATE SKIP LOCKED`, batch)
		if err != nil {
			return err
		}
		due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]uuid.UUID, error) {
			var p [2]uuid.UUID
			err := r.Scan(&p[0], &p[1])
			return p, err
		})
		if err != nil {
			return err
		}
		for _, d := range due {
			ev := events.MustNew(events.RunResumed, events.ReasonPayload{Reason: "timer_due"})
			ok, err := stats.tryRun(ctx, tx, d[0], d[0],
				`UPDATE runs SET available_at = NOW() + $2 * INTERVAL '1 millisecond' WHERE id = $1`,
				func(tx pgx.Tx) error {
					_, err := s.appendTx(ctx, tx, d[1], d[0], nil, nil, []events.Event{ev})
					return err
				})
			if err != nil {
				return err
			}
			if ok {
				stats.Resumed++
			}
		}
		return s.reapTasks(ctx, tx, batch, &stats)
	})
	return stats, err
}

// AgentSnapshot returns the agent configuration captured when the run was created.
func (s *Store) AgentSnapshot(ctx context.Context, tenantID, runID uuid.UUID) (json.RawMessage, error) {
	var snap json.RawMessage
	err := s.Pool.QueryRow(ctx, `SELECT agent_snapshot FROM runs WHERE tenant_id = $1 AND id = $2`,
		tenantID, runID).Scan(&snap)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return snap, err
}

// ---- Worker registry ----

type WorkerInfo struct {
	ID              string     `json:"id"`
	Status          string     `json:"status"`
	Hostname        string     `json:"hostname"`
	Concurrency     int        `json:"concurrency"`
	ActiveRuns      int        `json:"active_runs"`
	StartedAt       time.Time  `json:"started_at"`
	LastHeartbeatAt time.Time  `json:"last_heartbeat_at"`
	StoppedAt       *time.Time `json:"stopped_at,omitempty"`
}

func (s *Store) RegisterWorker(ctx context.Context, id, hostname string, concurrency int) error {
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO workers (id, status, hostname, concurrency) VALUES ($1, 'ACTIVE', $2, $3)
		ON CONFLICT (id) DO UPDATE SET status = 'ACTIVE', hostname = EXCLUDED.hostname,
			concurrency = EXCLUDED.concurrency, started_at = NOW(), last_heartbeat_at = NOW(), stopped_at = NULL`,
		id, hostname, concurrency)
	return err
}

func (s *Store) WorkerHeartbeat(ctx context.Context, id string, activeRuns int) error {
	_, err := s.Pool.Exec(ctx, `UPDATE workers SET last_heartbeat_at = NOW(), active_runs = $2 WHERE id = $1`,
		id, activeRuns)
	return err
}

func (s *Store) StopWorker(ctx context.Context, id string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE workers SET status = 'STOPPED', active_runs = 0, stopped_at = NOW() WHERE id = $1`, id)
	return err
}

// ListWorkers returns active workers plus those stopped in the last hour.
// An ACTIVE worker silent for 30s is reported as UNRESPONSIVE (likely crashed);
// its runs are recovered by lease expiry, independently of this status.
func (s *Store) ListWorkers(ctx context.Context) ([]WorkerInfo, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT id,
			CASE WHEN status = 'ACTIVE' AND last_heartbeat_at < NOW() - INTERVAL '30 seconds'
				THEN 'UNRESPONSIVE' ELSE status END,
			COALESCE(hostname, ''), concurrency, active_runs, started_at, last_heartbeat_at, stopped_at
		FROM workers
		WHERE status = 'ACTIVE' OR stopped_at > NOW() - INTERVAL '1 hour'
		ORDER BY started_at DESC`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (WorkerInfo, error) {
		var w WorkerInfo
		err := r.Scan(&w.ID, &w.Status, &w.Hostname, &w.Concurrency, &w.ActiveRuns, &w.StartedAt, &w.LastHeartbeatAt, &w.StoppedAt)
		return w, err
	})
}
