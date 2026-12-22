package store

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/retry"
)

func TestParkEvent(t *testing.T) {
	p := retry.Policy{MaxAttempts: 5, InitialInterval: time.Second, MaxInterval: 3 * time.Second, Multiplier: 2}
	now := time.Now().UTC()
	park := func(errorsSoFar int, cancel bool, cause error) (events.Type, events.ReasonPayload) {
		cur := events.NewRunState(uuid.New())
		cur.WorkerErrors, cur.CancelRequested = errorsSoFar, cancel
		e := parkEvent(cur, cause, p, now)
		r, err := events.Decode[events.ReasonPayload](e)
		if err != nil {
			t.Fatal(err)
		}
		return e.Type, r
	}
	boom := errors.New("boom")

	// Exponential, then capped.
	for i, want := range []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second} {
		typ, r := park(i, false, boom)
		if typ != events.RunWaiting || r.Reason != events.WorkerError || r.Until == nil || r.Until.Sub(now) != want {
			t.Errorf("error %d: %s %+v, want a wait of %v", i+1, typ, r, want)
		}
	}
	typ, r := park(4, false, boom)
	if typ != events.RunSuspended || r.Reason != events.WorkerError || r.Until != nil || r.Error == nil || r.Error.Message != "boom" {
		t.Errorf("last attempt: %s %+v", typ, r)
	}

	// An outage never uses up the attempts.
	typ, r = park(4, false, &net.OpError{Op: "dial", Err: errors.New("connection refused")})
	if typ != events.RunWaiting || r.Reason != events.DatabaseUnavailable || r.Until == nil {
		t.Errorf("outage: %s %+v", typ, r)
	}
	if typ, _ = park(0, true, boom); typ != events.RunCancelled {
		t.Errorf("cancel requested: %s", typ)
	}
}

func TestJournalText(t *testing.T) {
	if got := journalText("a\x00b\xffc"); got != "abc" {
		t.Errorf("got %q", got)
	}
	if got := journalText(strings.Repeat("é", 2000)); len(got) > 1003 {
		t.Errorf("%d bytes", len(got))
	}
}
