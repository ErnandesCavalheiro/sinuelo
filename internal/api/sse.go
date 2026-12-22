package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/deltas"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

// resyncEvery bounds how often a stream with a gap asks for the text again.
const resyncEvery = 500 * time.Millisecond

// streamEvents serves the run journal as Server-Sent Events. Each event's id
// is its sequence, so clients resume with Last-Event-ID. The stream ends once
// the run is terminal and fully delivered.
//
// With ?deltas=true it also sends, without an id, "step.delta" frames with the
// text of a model reply as it is written and "step.reset" frames that take it
// back. It is opt-in because a client that takes every frame for a journal
// event, as earlier SDKs do, would break on them.
func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request, runID uuid.UUID, after int64) {
	ctx := r.Context()
	tid := tenant(r)
	if _, err := s.Store.GetRun(ctx, tid, runID); err != nil {
		s.storeError(w, r, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "internal", "streaming unsupported")
		return
	}

	var (
		reply    replyText
		sub      *deltas.Sub
		incoming <-chan deltas.Delta
		announce <-chan time.Time
		resynced = time.Now()
	)
	if q := r.URL.Query().Get("deltas"); q == "true" || q == "1" {
		var err error
		if reply.ended, err = s.Store.LastSequenceOf(ctx, tid, runID, after, attemptEnds); err != nil {
			s.storeError(w, r, err)
			return
		}
		sub = s.deltas.Subscribe(ctx, s.Store.Pool, runID, s.Logger.Warn)
		defer sub.Close()
		incoming = sub.C
		t := time.NewTicker(deltas.AnnounceEvery)
		defer t.Stop()
		announce = t.C
		// Tells the SDKs that this server streams replies.
		w.Header().Set("Sinuelo-Deltas", "true")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	if sub != nil {
		s.announce(ctx, sub, true)
	}

	written := time.Now()
	flush := func() {
		flusher.Flush()
		written = time.Now()
	}
	// journal delivers the events after the last one sent. It reports false
	// when the stream is over.
	journal := func() bool {
		for {
			evs, err := s.Store.ListEvents(ctx, tid, runID, after, 500)
			if err != nil {
				return false
			}
			for _, e := range evs {
				if key := reply.event(e); key != "" {
					writeFrame(w, "step.reset", map[string]any{"step_key": key})
				}
				data, _ := json.Marshal(e)
				fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Sequence, e.Type, data)
				after = e.Sequence
			}
			if len(evs) > 0 {
				flush()
			}
			if len(evs) < 500 {
				run, err := s.Store.GetRun(ctx, tid, runID)
				return err == nil && (!run.Status.Terminal() || run.LastSequence > after)
			}
		}
	}

	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for more := journal(); more; {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			more = journal()
		case <-announce:
			s.announce(ctx, sub, false)
		case d := <-incoming:
			// The attempt's STEP_STARTED, and whatever came before it, goes
			// first; so does anything that ended the attempt.
			if d.Seq > after {
				more = journal()
			}
			text, first, gap := reply.delta(d)
			if gap && time.Since(resynced) > resyncEvery {
				s.announce(ctx, sub, true)
				resynced = time.Now()
			}
			if text != "" {
				payload := map[string]any{"step_key": d.StepKey, "text": text}
				if first {
					payload["first"] = true
				}
				writeFrame(w, "step.delta", payload)
				flush()
			}
		}
		if more && time.Since(written) > 15*time.Second {
			fmt.Fprint(w, ": keepalive\n\n")
			flush()
		}
	}
}

func (s *Server) announce(ctx context.Context, sub *deltas.Sub, resync bool) {
	if err := sub.Announce(ctx, s.Store.Pool, resync); err != nil && ctx.Err() == nil {
		s.Logger.Debug("could not ask for reply deltas", "err", err)
	}
}

// writeFrame sends a frame that is not a journal event: it has no id, so
// Last-Event-ID keeps referring to the journal.
func writeFrame(w http.ResponseWriter, event string, payload any) {
	data, _ := json.Marshal(map[string]any{"type": event, "payload": payload})
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
}

// turnStart is the sequence before the latest turn: the last message of a
// conversation, or the run's creation.
func (s *Server) turnStart(ctx context.Context, tid, runID uuid.UUID) (int64, error) {
	seq, err := s.Store.LastSequenceOf(ctx, tid, runID, 1<<62, []events.Type{events.RunCreated, events.MessageReceived})
	return max(seq-1, 0), err
}
