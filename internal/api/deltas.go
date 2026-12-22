package api

import (
	"encoding/json"
	"slices"

	"github.com/ErnandesCavalheiro/sinuelo/internal/deltas"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

// attemptEnds are the events after which text of an earlier attempt at a model
// call is no longer wanted: it completed, or what was written is to be thrown
// away. A new attempt always comes after one of them.
var attemptEnds = []events.Type{
	events.StepCompleted, events.StepFailed, events.StepRetryScheduled, events.StepRequeued,
	events.StepUnknown, events.RunRecovered, events.RunFailed, events.RunCancelled,
	// A worker that fails parks the run in the middle of an attempt.
	events.RunWaiting, events.RunSuspended,
}

// replyText is what one event stream has sent of the reply being written. It
// is what keeps a client from seeing wrong text: deltas may arrive late, from
// a worker that lost its lease, twice, or with pieces missing.
type replyText struct {
	ended int64  // sequence of the last attemptEnds event delivered
	step  string // the attempt being sent, if seq > 0
	seq   int64
	sent  int // bytes of its text
}

// event is told of each journal event before it is delivered. A step key
// back means the client must be told to discard that step's text.
func (t *replyText) event(e events.Event) (reset string) {
	if !slices.Contains(attemptEnds, e.Type) {
		return ""
	}
	t.ended = max(t.ended, e.Sequence)
	if t.seq == 0 || e.Sequence < t.seq {
		return ""
	}
	var p struct {
		StepKey string `json:"step_key"`
	}
	_ = json.Unmarshal(e.Payload, &p)
	if p.StepKey != "" && p.StepKey != t.step {
		return ""
	}
	if e.Type != events.StepCompleted {
		reset = t.step
	}
	t.seq, t.step, t.sent = 0, "", 0
	return reset
}

// delta is what to send of d, given that the journal up to its STEP_STARTED
// has been delivered. gap means a piece before it is missing.
func (t *replyText) delta(d deltas.Delta) (text string, first, gap bool) {
	if d.Seq <= t.ended || d.Seq < t.seq {
		return "", false, false
	}
	sent := t.sent
	if d.Seq != t.seq {
		sent = 0
	}
	if d.Offset > sent {
		return "", false, true
	}
	if d.Offset+len(d.Text) <= sent {
		return "", false, false
	}
	text = d.Text[sent-d.Offset:]
	t.step, t.seq, t.sent = d.StepKey, d.Seq, sent+len(text)
	return text, sent == 0, false
}
