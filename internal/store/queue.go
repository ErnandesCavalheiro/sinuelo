package store

import (
	"context"
	"time"
)

// Queue is a snapshot of shared state across all tenants, for operators:
// metrics and `sinuelo doctor`.
type Queue struct {
	Runs        map[string]int // unfinished runs by status
	Ready       int            // claimable now
	OldestReady time.Duration
	Approvals   int // pending decisions
	Unknown     int // steps to reconcile
	Tasks       int // tool calls waiting for a tool worker
	Workers     int // with a recent heartbeat
}

func (s *Store) QueueStats(ctx context.Context) (Queue, error) {
	q := Queue{Runs: map[string]int{}}
	rows, err := s.Pool.Query(ctx, `
		SELECT status, COUNT(*) FROM runs
		WHERE status IN ('PENDING','RUNNING','WAITING','SUSPENDED') GROUP BY status`)
	if err != nil {
		return q, err
	}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			rows.Close()
			return q, err
		}
		q.Runs[status] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return q, err
	}
	var oldest float64
	err = s.Pool.QueryRow(ctx, `
		SELECT
		  (SELECT COUNT(*) FROM runs WHERE status IN ('PENDING','WAITING') AND available_at <= NOW()),
		  (SELECT COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(available_at)), 0)
		     FROM runs WHERE status IN ('PENDING','WAITING') AND available_at <= NOW()),
		  (SELECT COUNT(*) FROM approvals WHERE status = 'PENDING'),
		  (SELECT COUNT(*) FROM steps WHERE status = 'UNKNOWN'),
		  (SELECT COUNT(*) FROM tasks WHERE status = 'PENDING'),
		  (SELECT COUNT(*) FROM workers WHERE status = 'ACTIVE' AND last_heartbeat_at > NOW() - INTERVAL '60 seconds')`).
		Scan(&q.Ready, &oldest, &q.Approvals, &q.Unknown, &q.Tasks, &q.Workers)
	q.OldestReady = time.Duration(oldest * float64(time.Second))
	return q, err
}
