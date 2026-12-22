package store

import (
	"container/list"
	"sync"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

// DefaultStateCacheBytes bounds the states a process keeps by default.
const DefaultStateCacheBytes = 64 << 20

// stateCache keeps the states of runs that pass from one writer to another, so
// that a tool result or a claim reads only the events added since this process
// last wrote to the run, not its whole journal.
//
// A kept state is a committed prefix of the journal, never more than that: it
// is added after the commit, and appendTx reads what follows it under the
// run's row lock. Behind is fine, and so is missing: the journal is replayed.
type stateCache struct {
	mu        sync.Mutex
	max, size int
	recent    *list.List // of *cachedState, the last used first
	byRun     map[uuid.UUID]*list.Element
}

type cachedState struct {
	tenantID uuid.UUID
	state    *events.RunState // never changed, only cloned under mu
	// eventID is the journal's id of the last event applied, to check that the
	// journal still has it: a restore or a failover can lose committed events.
	eventID int64
	size    int
}

// newStateCache returns nil, which keeps nothing, if maxBytes is 0.
func newStateCache(maxBytes int) *stateCache {
	if maxBytes <= 0 {
		return nil
	}
	return &stateCache{max: maxBytes, recent: list.New(), byRun: map[uuid.UUID]*list.Element{}}
}

// get returns a copy of the run's kept state, or nil.
func (c *stateCache) get(tenantID, runID uuid.UUID) (*events.RunState, int64) {
	if c == nil {
		return nil, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.byRun[runID]
	if !ok {
		return nil, 0
	}
	e := el.Value.(*cachedState)
	if e.tenantID != tenantID {
		return nil, 0
	}
	c.recent.MoveToFront(el)
	return e.state.Clone(), e.eventID
}

// add takes a committed append. Only runs that another writer will pick up are
// worth keeping: those parked or queued, and those with calls out at tool
// workers. A run that stays with its worker has its state there, and one with
// no steps yet costs nothing to replay.
func (c *stateCache) add(a Appended) {
	if c == nil {
		return
	}
	st := a.State
	if st.Status.Terminal() {
		c.drop(st.RunID)
		return
	}
	if len(st.Steps) == 0 || st.Status == domain.RunRunning && !hasDispatched(st) {
		return
	}
	size := stateSize(st)
	if size > c.max {
		c.drop(st.RunID)
		return
	}
	// The caller still owns st and goes on using it.
	e := &cachedState{tenantID: a.TenantID, state: st.Clone(), eventID: a.Events[len(a.Events)-1].ID, size: size}

	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.byRun[st.RunID]; ok {
		// Two commits can report out of order.
		if el.Value.(*cachedState).state.LastSequence > e.state.LastSequence {
			return
		}
		c.remove(el)
	}
	c.byRun[st.RunID] = c.recent.PushFront(e)
	c.size += size
	for c.size > c.max {
		c.remove(c.recent.Back())
	}
}

func (c *stateCache) drop(runID uuid.UUID) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.byRun[runID]; ok {
		c.remove(el)
	}
}

func (c *stateCache) remove(el *list.Element) {
	e := c.recent.Remove(el).(*cachedState)
	delete(c.byRun, e.state.RunID)
	c.size -= e.size
}

func hasDispatched(s *events.RunState) bool {
	for _, st := range s.Batch() {
		if st.Dispatched && !st.Status.Terminal() {
			return true
		}
	}
	return false
}

// stateSize estimates the memory a state holds: its texts, and a fixed part
// for each step and message.
func stateSize(s *events.RunState) int {
	n := 1024 + len(s.Input) + len(s.Output)
	for _, st := range s.Steps {
		n += 768 + len(st.Input) + len(st.Output)
		if st.Approval != nil {
			n += 256 + len(st.Approval.Input)
		}
	}
	for _, m := range s.Messages {
		n += 128 + len(m.Text)
	}
	return n
}
