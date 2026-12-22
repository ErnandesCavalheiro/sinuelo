package api

import (
	"encoding/json"
	"testing"

	"github.com/ErnandesCavalheiro/sinuelo/internal/deltas"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

func ev(seq int64, t events.Type, key string) events.Event {
	b, _ := json.Marshal(map[string]string{"step_key": key})
	return events.Event{Sequence: seq, Type: t, Payload: b}
}

func TestReplyText(t *testing.T) {
	var r replyText
	send := func(seq int64, offset int, text, want string, first, gap bool) {
		t.Helper()
		got, f, g := r.delta(deltas.Delta{StepKey: "llm:1", Seq: seq, Offset: offset, Text: text})
		if got != want || f != first || g != gap {
			t.Fatalf("delta(seq %d, offset %d, %q) = %q %v %v", seq, offset, text, got, f, g)
		}
	}
	see := func(seq int64, typ events.Type, key, reset string) {
		t.Helper()
		if got := r.event(ev(seq, typ, key)); got != reset {
			t.Fatalf("%s at %d resets %q, want %q", typ, seq, got, reset)
		}
	}
	see(3, events.StepStarted, "llm:1", "")
	send(3, 4, "lost", "", false, true) // a late subscriber, or a lost piece: nothing shown
	send(3, 0, "Hel", "Hel", true, false)
	send(3, 3, "lo ", "lo ", false, false)
	send(3, 9, "rld", "", false, true)
	send(3, 0, "Hello wo", "wo", false, false) // resync: only what is new
	send(3, 0, "Hello", "", false, false)

	see(4, events.RunRecovered, "", "llm:1") // its worker died
	send(3, 8, "rld", "", false, false)      // the old worker is still writing
	see(5, events.RunStarted, "", "")
	see(6, events.StepRequeued, "llm:1", "")
	see(7, events.StepStarted, "llm:1", "")
	send(3, 0, "Hello world", "", false, false)
	send(7, 0, "Good", "Good", true, false)
	see(8, events.StepCompleted, "llm:1", "")
	send(7, 4, "bye", "", false, false) // late: the journal has the whole text

	send(10, 0, "a", "a", true, false)
	see(11, events.StepRetryScheduled, "llm:2", "") // another step's
	send(12, 0, "b", "b", true, false)
	see(13, events.StepRetryScheduled, "llm:1", "llm:1")
	send(14, 0, "c", "c", true, false)
	see(15, events.RunWaiting, "", "llm:1") // its worker failed and parked the run
	see(16, events.RunCancelled, "", "")    // nothing left to take back
}
