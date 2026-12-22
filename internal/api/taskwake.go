package api

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// taskWake turns NOTIFY sinuelo_tasks_pending into wake-ups for long-polling
// tool workers, one waiter per notification: waking all of them sent every
// poll to Postgres at once and multiplied lock waits under load. The
// notification names the task's tenant, agent and tool, and the oldest
// waiter that serves them is woken.
//
// A waiter registers before it looks for a task, so a task that appears
// between the look and the wait still wakes it. A waiter that got as many
// tasks as it asked for wakes the next one of its tenant, since more may be
// queued. A waiter that leaves with a wake-up it did not use passes it on.
type taskWake struct {
	once      sync.Once
	mu        sync.Mutex
	waiters   []*taskWaiter // oldest first
	listening atomic.Bool
}

type taskWaiter struct {
	ch     chan struct{}
	tenant uuid.UUID
	serves map[store.AgentTool]bool
}

// taskNotice is the payload of a sinuelo_tasks_pending notification.
type taskNotice struct {
	Tenant uuid.UUID `json:"tenant"`
	Agent  string    `json:"agent"`
	Tool   string    `json:"tool"`
}

// match reports whether w can take a task like n; nil n matches any waiter
// of the tenant.
func (w *taskWaiter) match(tenant uuid.UUID, at *store.AgentTool) bool {
	return w.tenant == tenant && (at == nil || w.serves[*at])
}

func (t *taskWake) start(st *store.Store, runs *runWake, warn func(string, ...any)) {
	t.once.Do(func() { go t.loop(st, runs, warn) })
}

func (t *taskWake) register(tenant uuid.UUID, serves []store.AgentTool) *taskWaiter {
	w := &taskWaiter{ch: make(chan struct{}, 1), tenant: tenant, serves: make(map[store.AgentTool]bool, len(serves))}
	for _, at := range serves {
		w.serves[at] = true
	}
	t.mu.Lock()
	t.waiters = append(t.waiters, w)
	t.mu.Unlock()
	return w
}

// unregister removes w; a wake-up it did not use goes to the next waiter of
// its tenant.
func (t *taskWake) unregister(w *taskWaiter) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if i := slices.Index(t.waiters, w); i >= 0 {
		t.waiters = slices.Delete(t.waiters, i, i+1)
	}
	select {
	case <-w.ch:
		t.wakeLocked(w.tenant, nil)
	default:
	}
}

// wake wakes the oldest waiter that can take a task of tenant (and at, if
// given).
func (t *taskWake) wake(tenant uuid.UUID, at *store.AgentTool) {
	t.mu.Lock()
	t.wakeLocked(tenant, at)
	t.mu.Unlock()
}

func (t *taskWake) wakeLocked(tenant uuid.UUID, at *store.AgentTool) {
	for i, w := range t.waiters {
		if !w.match(tenant, at) {
			continue
		}
		t.waiters = slices.Delete(t.waiters, i, i+1)
		w.ch <- struct{}{} // cap 1, and a waiter is in the list only until woken
		return
	}
}

func (t *taskWake) wakeAll() {
	t.mu.Lock()
	for _, w := range t.waiters {
		w.ch <- struct{}{}
	}
	t.waiters = nil
	t.mu.Unlock()
}

// fallback is how often a waiter looks again without a notification.
func (t *taskWake) fallback() time.Duration {
	if t.listening.Load() {
		return time.Second
	}
	return 200 * time.Millisecond
}

// loop runs for the life of the process, reconnecting after errors. The same
// connection hears about runs, for runs.
func (t *taskWake) loop(st *store.Store, runs *runWake, warn func(string, ...any)) {
	for {
		if err := t.listenOnce(context.Background(), st, runs); err != nil {
			warn("notifications lost; polling until reconnected", "err", err)
		}
		t.listening.Store(false)
		t.wakeAll() // waiters look again now rather than after a long fallback
		runs.wakeAll()
		time.Sleep(time.Second)
	}
}

func (t *taskWake) listenOnce(ctx context.Context, st *store.Store, runs *runWake) error {
	// A connection of its own, outside the pool: a pooled one held forever
	// would make Pool.Close wait on shutdown, and would take a slot.
	conn, err := pgx.ConnectConfig(ctx, st.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN sinuelo_tasks_pending; LISTEN "+store.RunSettledChannel); err != nil {
		return err
	}
	t.listening.Store(true)
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if n.Channel == store.RunSettledChannel {
			if id, err := uuid.Parse(n.Payload); err == nil {
				runs.wake(id)
			}
			continue
		}
		var notice taskNotice
		if json.Unmarshal([]byte(n.Payload), &notice) != nil {
			t.wakeAll() // not ours to parse: wake everyone rather than lose it
			continue
		}
		t.wake(notice.Tenant, &store.AgentTool{Agent: notice.Agent, Tool: notice.Tool})
	}
}
