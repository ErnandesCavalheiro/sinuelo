package deltas

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Hub is a server's end: it hands each run's deltas to the event streams that
// follow it. The zero value is ready; it connects on the first Subscribe.
type Hub struct {
	once  sync.Once
	ready chan struct{} // closed once LISTEN first succeeded or failed

	mu   sync.Mutex
	subs map[uuid.UUID]map[*Sub]bool
}

// Sub receives one run's deltas. A reader that falls behind loses some, which
// it sees as a gap in Offset.
type Sub struct {
	C     chan Delta
	hub   *Hub
	runID uuid.UUID
}

// Subscribe starts receiving a run's deltas. Follow it with Announce, and
// only for a run the caller has checked it may read.
func (h *Hub) Subscribe(ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID, warn func(string, ...any)) *Sub {
	h.once.Do(func() {
		h.ready = make(chan struct{})
		go h.loop(pool, warn)
	})
	select {
	case <-h.ready:
	case <-ctx.Done():
	}
	s := &Sub{C: make(chan Delta, 1024), hub: h, runID: runID}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs == nil {
		h.subs = map[uuid.UUID]map[*Sub]bool{}
	}
	if h.subs[runID] == nil {
		h.subs[runID] = map[*Sub]bool{}
	}
	h.subs[runID][s] = true
	return s
}

func (s *Sub) Close() {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	delete(s.hub.subs[s.runID], s)
	if len(s.hub.subs[s.runID]) == 0 {
		delete(s.hub.subs, s.runID)
	}
}

// Announce tells workers that the run is watched; resync asks for the text
// so far to be sent again.
func (s *Sub) Announce(ctx context.Context, pool *pgxpool.Pool, resync bool) error {
	b, _ := json.Marshal(watch{RunID: s.runID, Resync: resync})
	_, err := pool.Exec(ctx, `SELECT pg_notify($1, $2)`, WatchChannel, string(b))
	return err
}

func (h *Hub) dispatch(d Delta) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs[d.RunID] {
		select {
		case s.C <- d:
		default:
		}
	}
}

// loop runs for the life of the process, reconnecting after errors.
func (h *Hub) loop(pool *pgxpool.Pool, warn func(string, ...any)) {
	var once sync.Once
	ready := func() { once.Do(func() { close(h.ready) }) }
	for {
		if err := h.listen(context.Background(), pool, ready); err != nil {
			warn("reply streaming lost its connection; reconnecting", "err", err)
		}
		ready() // don't hold subscribers while the database is away
		time.Sleep(time.Second)
	}
}

func (h *Hub) listen(ctx context.Context, pool *pgxpool.Pool, ready func()) error {
	// A connection of its own, outside the pool, like the task listener's.
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+Channel); err != nil {
		return err
	}
	ready()
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if d, ok := decode[Delta](n.Payload); ok {
			h.dispatch(d)
		}
	}
}
