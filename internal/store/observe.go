package store

import (
	"context"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

// Appended describes events that were committed to a run's journal.
type Appended struct {
	TenantID uuid.UUID
	State    *events.RunState // the run after the events
	Events   []events.Event
}

// Observer is told about every committed journal append, after the commit.
// It runs on the caller's goroutine and must be quick (logging, metrics).
type Observer func(Appended)

type obsKey struct{}

type obsBuf struct {
	mu    sync.Mutex
	items []Appended
}

// inTx runs fn in a transaction and, once it commits, keeps the states it
// appended to and reports the appends to the observer. A rolled-back
// transaction does neither.
func (s *Store) inTx(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	buf, nested := ctx.Value(obsKey{}).(*obsBuf)
	if !nested {
		buf = &obsBuf{}
		ctx = context.WithValue(ctx, obsKey{}, buf)
	}
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error { return fn(ctx, tx) })
	if err != nil || nested {
		return err
	}
	for _, a := range buf.items {
		s.states.add(a)
		if s.Observer != nil {
			s.Observer(a)
		}
	}
	return nil
}

func recordAppend(ctx context.Context, a Appended) {
	if buf, ok := ctx.Value(obsKey{}).(*obsBuf); ok {
		buf.mu.Lock()
		buf.items = append(buf.items, a)
		buf.mu.Unlock()
	}
}
