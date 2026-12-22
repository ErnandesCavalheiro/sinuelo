// Package deltas carries the text of a model reply from the worker writing it
// to the server's event streams, over Postgres NOTIFY. Nothing here is
// journaled: a delta may be lost at any point, and the journal's STEP_COMPLETED
// stays the truth (docs/decisions.md, "Token streaming").
//
// A worker publishes only the runs somebody watches. A server announces those
// on the watch channel while it has a subscriber; an announcement that asks to
// resync makes the worker send the reply again from its start.
package deltas

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// The NOTIFY channels.
const (
	Channel      = "sinuelo_deltas" // worker → servers: Delta
	WatchChannel = "sinuelo_watch"  // server → workers: watch
)

const (
	// Interval is the least time between a worker's publications: what
	// arrives meanwhile goes in one batch.
	Interval = 40 * time.Millisecond
	// AnnounceEvery is how often a server repeats what it watches.
	AnnounceEvery = 2 * time.Second
	// watchTTL is how long a worker keeps publishing a run after its last
	// announcement.
	watchTTL = 3 * AnnounceEvery
	// maxText is the most text in one notification. Escaped as JSON a byte
	// takes at most 6, which keeps the payload under Postgres's 8000.
	maxText = 1200
)

// Delta is a piece of the text of one attempt at a model step.
type Delta struct {
	RunID   uuid.UUID `json:"r"`
	StepKey string    `json:"k"`
	// Seq is the sequence of the attempt's STEP_STARTED event. It tells
	// attempts apart, also those of a worker that has lost its lease.
	Seq int64 `json:"s"`
	// Offset is where Text starts in the attempt's text, in bytes.
	Offset int    `json:"o"`
	Text   string `json:"t"`
}

type watch struct {
	RunID  uuid.UUID `json:"r"`
	Resync bool      `json:"resync,omitempty"`
}

func decode[T any](payload string) (T, bool) {
	var v T
	return v, json.Unmarshal([]byte(payload), &v) == nil
}
