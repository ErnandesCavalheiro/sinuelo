package api

import (
	"testing"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

func woken(w *taskWaiter) bool {
	select {
	case <-w.ch:
		return true
	default:
		return false
	}
}

func TestTaskWakeWakesOneMatchingWaiter(t *testing.T) {
	var tw taskWake
	a, b := uuid.New(), uuid.New()
	lookup := store.AgentTool{Agent: "support", Tool: "lookup"}
	other := tw.register(b, []store.AgentTool{lookup})                             // another tenant
	wrong := tw.register(a, []store.AgentTool{{Agent: "support", Tool: "refund"}}) // another tool
	first := tw.register(a, []store.AgentTool{lookup})
	second := tw.register(a, []store.AgentTool{lookup})

	tw.wake(a, &lookup)
	if !woken(first) || woken(second) || woken(other) || woken(wrong) {
		t.Fatal("want only the oldest waiter of the tenant that serves the tool")
	}
	tw.wake(a, &lookup)
	if !woken(second) {
		t.Fatal("second notification should wake the next matching waiter")
	}
	tw.wake(a, &lookup) // nobody left for it
	if woken(other) || woken(wrong) {
		t.Fatal("woke a waiter that cannot take the task")
	}
}

func TestTaskWakeUnusedWakeUpIsPassedOn(t *testing.T) {
	var tw taskWake
	tenant := uuid.New()
	at := store.AgentTool{Agent: "a", Tool: "t"}
	leaving := tw.register(tenant, []store.AgentTool{at})
	next := tw.register(tenant, []store.AgentTool{at})
	tw.wake(tenant, &at) // goes to leaving, which then leaves without using it
	tw.unregister(leaving)
	if !woken(next) {
		t.Fatal("an unused wake-up must go to the next waiter")
	}
}

func TestTaskWakeAll(t *testing.T) {
	var tw taskWake
	ws := []*taskWaiter{tw.register(uuid.New(), nil), tw.register(uuid.New(), nil)}
	tw.wakeAll()
	for _, w := range ws {
		if !woken(w) {
			t.Fatal("wakeAll must wake every waiter")
		}
	}
	if len(tw.waiters) != 0 {
		t.Fatal("woken waiters must leave the list")
	}
}
