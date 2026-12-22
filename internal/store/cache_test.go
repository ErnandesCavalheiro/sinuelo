package store

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

// parked is a run waiting with one step whose input has size bytes.
func parked(t *testing.T, runID uuid.UUID, size int) Appended {
	t.Helper()
	in, _ := json.Marshal(strings.Repeat("x", size))
	s := events.NewRunState(runID)
	evs := []events.Event{
		events.MustNew(events.RunCreated, events.RunCreatedPayload{}),
		events.MustNew(events.RunStarted, nil),
		events.MustNew(events.StepScheduled, events.StepScheduledPayload{StepKey: "a", StepID: uuid.New(),
			StepType: "TOOL_CALL", Input: in, IdempotencyKey: "a"}),
		events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: "tool:a"}),
	}
	for i := range evs {
		evs[i].Sequence, evs[i].ID = int64(i+1), int64(i+100)
		if err := s.Apply(evs[i]); err != nil {
			t.Fatal(err)
		}
	}
	return Appended{TenantID: uuid.Nil, State: s, Events: evs}
}

func TestStateCache(t *testing.T) {
	c := newStateCache(30_000)
	a, b, d := uuid.New(), uuid.New(), uuid.New()
	c.add(parked(t, a, 1000))
	c.add(parked(t, b, 1000))
	if s, id := c.get(uuid.Nil, a); s == nil || id != 103 || s.LastSequence != 4 {
		t.Fatalf("got %v %d", s, id)
	}
	if s, _ := c.get(uuid.New(), a); s != nil {
		t.Fatal("another tenant read the state")
	}

	// What a reader does to its copy stays with it.
	s, _ := c.get(uuid.Nil, a)
	ev := events.MustNew(events.RunResumed, nil)
	ev.Sequence = 5
	if err := s.Apply(ev); err != nil {
		t.Fatal(err)
	}
	if kept, _ := c.get(uuid.Nil, a); kept.LastSequence != 4 {
		t.Fatal("the kept state changed")
	}

	// The bound evicts the least recently used.
	c.add(parked(t, d, 25_000))
	if s, _ := c.get(uuid.Nil, b); s != nil {
		t.Fatal("b should have been evicted")
	}
	if s, _ := c.get(uuid.Nil, d); s == nil || c.size > c.max {
		t.Fatalf("d missing, or size %d over %d", c.size, c.max)
	}
	c.add(parked(t, d, 40_000))
	if s, _ := c.get(uuid.Nil, d); s != nil {
		t.Fatal("kept a state bigger than the cache")
	}

	// A commit that reports late does not replace a newer state.
	newer := parked(t, a, 10)
	newer.State.LastSequence = 9
	c.add(newer)
	c.add(parked(t, a, 10))
	if s, _ := c.get(uuid.Nil, a); s.LastSequence != 9 {
		t.Fatal("an older state replaced a newer one")
	}

	// A finished run is forgotten.
	end := parked(t, a, 10)
	ev = events.MustNew(events.RunCancelled, nil)
	ev.Sequence = 5
	if err := end.State.Apply(ev); err != nil {
		t.Fatal(err)
	}
	c.add(end)
	if s, _ := c.get(uuid.Nil, a); s != nil || c.size != 0 || c.recent.Len() != 0 {
		t.Fatalf("size %d, %d kept", c.size, c.recent.Len())
	}

	off := newStateCache(0)
	off.add(parked(t, a, 10))
	if s, _ := off.get(uuid.Nil, a); s != nil {
		t.Fatal("a disabled cache kept a state")
	}
}
