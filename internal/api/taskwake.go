package api

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// taskWake turns NOTIFY sinuelo_tasks_pending into wake-ups for every
// long-polling tool worker. A waiter takes the current channel before it
// looks for a task; a notification closes it and installs a new one, so a
// task that appears between the look and the wait is never missed.
type taskWake struct {
	once      sync.Once
	mu        sync.Mutex
	ch        chan struct{}
	listening atomic.Bool
}

func (t *taskWake) start(st *store.Store, warn func(string, ...any)) {
	t.once.Do(func() {
		t.ch = make(chan struct{})
		go t.loop(st, warn)
	})
}

func (t *taskWake) wait() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ch
}

func (t *taskWake) fire() {
	t.mu.Lock()
	close(t.ch)
	t.ch = make(chan struct{})
	t.mu.Unlock()
}

// fallback is how often a waiter looks again without a notification.
func (t *taskWake) fallback() time.Duration {
	if t.listening.Load() {
		return time.Second
	}
	return 200 * time.Millisecond
}

// loop runs for the life of the process, reconnecting after errors.
func (t *taskWake) loop(st *store.Store, warn func(string, ...any)) {
	for {
		if err := t.listenOnce(context.Background(), st); err != nil {
			warn("task notifications lost; polling until reconnected", "err", err)
		}
		t.listening.Store(false)
		t.fire() // waiters look again now rather than after a long fallback
		time.Sleep(time.Second)
	}
}

func (t *taskWake) listenOnce(ctx context.Context, st *store.Store) error {
	// A connection of its own, outside the pool: a pooled one held forever
	// would make Pool.Close wait on shutdown, and would take a slot.
	conn, err := pgx.ConnectConfig(ctx, st.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN sinuelo_tasks_pending"); err != nil {
		return err
	}
	t.listening.Store(true)
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return err
		}
		t.fire()
	}
}
