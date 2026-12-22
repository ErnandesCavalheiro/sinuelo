package api

import (
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// maxRunWait is the longest GET /v1/runs/{id} holds a request: below the 60 s
// after which many proxies drop an idle one.
const maxRunWait = 30 * time.Second

// runWake wakes the requests that wait for a run, all of them: unlike a task,
// a run that has ended is news to everyone who asked.
type runWake struct {
	mu      sync.Mutex
	waiters map[uuid.UUID][]chan struct{}
}

func (t *runWake) register(id uuid.UUID) chan struct{} {
	ch := make(chan struct{}, 1)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.waiters == nil {
		t.waiters = map[uuid.UUID][]chan struct{}{}
	}
	t.waiters[id] = append(t.waiters[id], ch)
	return ch
}

func (t *runWake) unregister(id uuid.UUID, ch chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	left := slices.DeleteFunc(t.waiters[id], func(c chan struct{}) bool { return c == ch })
	if len(left) == 0 {
		delete(t.waiters, id)
	} else {
		t.waiters[id] = left
	}
}

func (t *runWake) wake(id uuid.UUID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.wakeLocked(id)
}

func (t *runWake) wakeAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id := range t.waiters {
		t.wakeLocked(id)
	}
}

func (t *runWake) wakeLocked(id uuid.UUID) {
	for _, ch := range t.waiters[id] {
		select {
		case ch <- struct{}{}:
		default: // already has one it has not seen
		}
	}
}

// runWait reads wait_seconds and until from the query. ok is false once it
// has answered with an error.
func runWait(w http.ResponseWriter, r *http.Request) (wait time.Duration, done func(store.Run) bool, ok bool) {
	ended := func(run store.Run) bool { return run.Status.Terminal() }
	q := r.URL.Query()
	switch q.Get("until") {
	case "", "end":
		done = ended
	case "reply":
		done = func(run store.Run) bool {
			return ended(run) || run.Status == domain.RunWaiting && run.SuspendReason != nil && *run.SuspendReason == events.WaitingForMessage
		}
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", `until must be "end" or "reply"`)
		return 0, nil, false
	}
	if v := q.Get("wait_seconds"); v != "" {
		secs, err := strconv.ParseFloat(v, 64)
		if err != nil || !(secs >= 0) {
			writeError(w, http.StatusBadRequest, "invalid_request", "wait_seconds must be a number, 0 or more")
			return 0, nil, false
		}
		wait = time.Duration(min(secs, maxRunWait.Seconds()) * float64(time.Second))
	}
	return wait, done, true
}

// getRun answers with the run. With wait_seconds it holds the request until
// the run ends (until=end, the default) or also until the agent waits for a
// message (until=reply), and then or when the time is up answers with the run
// as it is.
func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	wait, done, ok := runWait(w, r)
	if !ok {
		return
	}
	var woken chan struct{}
	if wait > 0 {
		s.tasks.start(s.Store, &s.runs, s.Logger.Warn)
		woken = s.runs.register(id) // before looking, so an end meanwhile wakes us
		defer s.runs.unregister(id, woken)
	}
	deadline := time.Now().Add(wait)
	stopping := false
	for {
		run, err := s.Store.GetRun(r.Context(), tenant(r), id)
		if err != nil {
			if r.Context().Err() == nil {
				s.storeError(w, r, err)
			}
			return
		}
		left := time.Until(deadline)
		if left <= 0 || done(run) || stopping {
			writeJSON(w, http.StatusOK, run)
			return
		}
		// Workers of an older version do not notify, so look now and then.
		select {
		case <-r.Context().Done():
			return
		case <-woken:
		case <-s.Stopping:
			stopping = true
		case <-time.After(min(s.tasks.fallback(), left)):
		}
	}
}
