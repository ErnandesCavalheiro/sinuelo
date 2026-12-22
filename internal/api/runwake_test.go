package api

import (
	"testing"

	"github.com/google/uuid"
)

func TestRunWakeWakesEveryoneWhoWaitsForTheRun(t *testing.T) {
	var rw runWake
	a, b := uuid.New(), uuid.New()
	first, second, other := rw.register(a), rw.register(a), rw.register(b)
	rw.wake(a)
	rw.wake(a) // not seen yet: must not block
	if len(first) != 1 || len(second) != 1 || len(other) != 0 {
		t.Fatal("want both waiters of the run, and only those")
	}
	rw.wakeAll()
	if len(other) != 1 {
		t.Fatal("wakeAll must reach every run")
	}
	rw.unregister(a, first)
	rw.unregister(a, second)
	rw.unregister(b, other)
	if len(rw.waiters) != 0 {
		t.Fatalf("left behind: %v", rw.waiters)
	}
	rw.wake(a) // nobody
}
