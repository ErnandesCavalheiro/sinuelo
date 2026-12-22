package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

// frame is one Server-Sent Event: a journal event, or a delta or reset.
type frame struct {
	ID, Event string
	Data      struct {
		Sequence int64           `json:"sequence"`
		Payload  json.RawMessage `json:"payload"`
	}
}

func (f frame) field(name string) any {
	var p map[string]any
	_ = json.Unmarshal(f.Data.Payload, &p)
	return p[name]
}

func (f frame) text() string { s, _ := f.field("text").(string); return s }

type sse struct {
	t      *testing.T
	frames chan frame // closed when the server ends the stream
	seen   []frame
	reply  string // what a client that follows the rules would be showing
}

func (e *env) follow(runID uuid.UUID, query string, lastID int64) *sse {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	e.t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/v1/runs/"+runID.String()+"/events"+query, nil)
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Accept", "text/event-stream")
	if lastID > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(lastID, 10))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	if res.StatusCode != 200 {
		e.t.Fatalf("stream: %d", res.StatusCode)
	}
	s := &sse{t: e.t, frames: make(chan frame, 1000)}
	go func() {
		defer close(s.frames)
		defer res.Body.Close()
		lines := bufio.NewScanner(res.Body)
		lines.Buffer(nil, 1<<20)
		var f frame
		for lines.Scan() {
			name, value, _ := strings.Cut(lines.Text(), ": ")
			switch name {
			case "id":
				f.ID = value
			case "event":
				f.Event = value
			case "data":
				_ = json.Unmarshal([]byte(value), &f.Data)
			case "":
				if f.Event != "" {
					s.frames <- f
				}
				f = frame{}
			}
		}
	}()
	return s
}

// until reads frames up to the first that cond accepts, keeping reply as a
// client would.
func (s *sse) until(what string, cond func(frame) bool) frame {
	s.t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case f, ok := <-s.frames:
			if !ok {
				s.t.Fatalf("stream ended before %s; got %s", what, s.kinds())
			}
			s.seen = append(s.seen, f)
			switch f.Event {
			case "step.delta":
				if f.ID != "" {
					s.t.Fatalf("delta frame with id %q", f.ID)
				}
				if f.field("first") == true {
					s.reply = ""
				}
				s.reply += f.text()
			case "step.reset":
				if f.ID != "" {
					s.t.Fatalf("reset frame with id %q", f.ID)
				}
				s.reply = ""
			}
			if cond(f) {
				return f
			}
		case <-timeout:
			s.t.Fatalf("no %s in time; got %s", what, s.kinds())
		}
	}
}

func (s *sse) kinds() string {
	var b []string
	for _, f := range s.seen {
		b = append(b, f.Event)
	}
	return strings.Join(b, " ")
}

func (s *sse) count(event string) (n int) {
	for _, f := range s.seen {
		if f.Event == event {
			n++
		}
	}
	return n
}

func is(event string) func(frame) bool { return func(f frame) bool { return f.Event == event } }

// listening gives a worker just started the time to LISTEN: an announcement
// made before is only repeated seconds later.
func listening() { time.Sleep(300 * time.Millisecond) }

// story is a scripted reply long enough to be caught in the middle: its words
// come every delayMS.
const story = "one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen"

func (e *env) storyAgent(delayMS int, extra map[string]any) uuid.UUID {
	cfg := map[string]any{"model": "script:story", "script": []any{
		map[string]any{"text": story, "delay_ms": 100, "chunk_delay_ms": delayMS},
		map[string]any{"text": "the second answer", "delay_ms": 100, "chunk_delay_ms": delayMS},
	}}
	for k, v := range extra {
		cfg[k] = v
	}
	return e.llmAgent(cfg)
}

func replies(t *testing.T, evs []events.Event) (out []string) {
	t.Helper()
	for _, ev := range evs {
		if strings.Contains(string(ev.Type), "delta") || strings.Contains(string(ev.Type), "reset") {
			t.Fatalf("journaled %s", ev.Type)
		}
		if ev.Type == events.StepCompleted {
			var p struct {
				Output struct {
					Text string `json:"text"`
				} `json:"output"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			out = append(out, p.Output.Text)
		}
	}
	return out
}

func TestReplyIsStreamed(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	agentID := e.storyAgent(30, nil)
	startLLMWorker(t, "", "")
	listening()
	runID := e.startRun(agentID)
	early := e.follow(runID, "?deltas=true", 0)
	plain := e.follow(runID, "", 0)

	early.until("some text", func(f frame) bool { return len(early.reply) > 10 })
	if !strings.HasPrefix(story, early.reply) {
		t.Fatalf("showing %q", early.reply)
	}
	// Somebody who arrives late gets the text from its start, or nothing.
	late := e.follow(runID, "?deltas=1", 0)
	for _, s := range []*sse{early, late} {
		s.until("completion", func(f frame) bool {
			if f.Event == "step.delta" && !strings.HasPrefix(story, s.reply) {
				t.Fatalf("showing %q", s.reply)
			}
			return f.Event == "STEP_COMPLETED"
		})
		if s.count("step.delta") < 2 || s.count("step.reset") != 0 || !strings.HasPrefix(story, s.reply) {
			t.Fatalf("reply %q, frames %s", s.reply, s.kinds())
		}
		s.until("the end", is("RUN_COMPLETED"))
	}
	plain.until("the end", is("RUN_COMPLETED"))
	if plain.count("step.delta") != 0 {
		t.Fatalf("deltas nobody asked for: %s", plain.kinds())
	}
	if got := replies(t, e.journal(runID)); len(got) != 1 || got[0] != story {
		t.Fatalf("journaled replies %q", got)
	}

	// Resuming from an event id gives the journal after it, and no deltas of
	// steps that are over.
	resumed := e.follow(runID, "?deltas=true", 2)
	if f := resumed.until("an event", func(frame) bool { return true }); f.ID != "3" {
		t.Fatalf("first frame %s %s", f.ID, f.Event)
	}

	// Another tenant sees neither.
	other := newEnv(t)
	if code := other.do("GET", "/v1/runs/"+runID.String()+"/events?deltas=true", nil,
		map[string]string{"Accept": "text/event-stream"}, nil); code != 404 {
		t.Fatalf("other tenant: %d", code)
	}
}

// A worker dies while the reply is being written. The client is told to throw
// the text away, then gets the whole reply; the journal has it once. Text the
// dead worker still sends is not shown.
func TestWorkerKilledMidStream(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	runID := e.startRun(e.storyAgent(150, nil))
	s := e.follow(runID, "?deltas=true", 0)
	cfg := fastConfig("dies", 1)
	cfg.LeaseDuration, cfg.HeartbeatInterval, cfg.ReaperInterval = 500*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond
	first := startWorker(t, cfg)
	s.until("some text", func(frame) bool { return len(s.reply) > 8 })
	var oldSeq int64
	for _, f := range s.seen {
		if f.Event == "STEP_STARTED" {
			oldSeq = f.Data.Sequence
		}
	}
	first.crash()
	cfg.ID = "takes-over"
	startWorker(t, cfg)

	s.until("the reset", is("step.reset"))
	if s.reply != "" {
		t.Fatalf("still showing %q", s.reply)
	}
	// A zombie: the old attempt's text, published after the reset.
	b, _ := json.Marshal(map[string]any{"r": runID, "k": "llm:1", "s": oldSeq, "o": 0, "t": "ZOMBIE"})
	if _, err := st.Pool.Exec(context.Background(), `SELECT pg_notify('sinuelo_deltas', $1)`, string(b)); err != nil {
		t.Fatal(err)
	}
	s.until("completion", func(f frame) bool {
		if f.Event == "step.delta" && !strings.HasPrefix(story, s.reply) {
			t.Fatalf("showing %q", s.reply)
		}
		return f.Event == "STEP_COMPLETED"
	})
	s.until("the end", is("RUN_COMPLETED"))
	if s.count("step.reset") != 1 || s.reply != story {
		t.Fatalf("reply %q, frames %s", s.reply, s.kinds())
	}
	evs := e.journal(runID)
	if got := replies(t, evs); len(got) != 1 || got[0] != story || count(evs, events.RunRecovered) != 1 {
		t.Fatalf("replies %q, recovered %d", got, count(evs, events.RunRecovered))
	}
}

// The provider fails in the middle of a stream: the step is retried, as any
// other overload, and the client starts over.
func TestProviderErrorMidStream(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	stream := func(text string, fail bool) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/event-stream")
			send := func(event, data string) {
				fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
				w.(http.Flusher).Flush()
				time.Sleep(100 * time.Millisecond)
			}
			send("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":10,"output_tokens":1}}}`)
			send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			b, _ := json.Marshal(text)
			send("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":`+string(b)+`}}`)
			if fail {
				send("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
				return
			}
			send("content_block_stop", `{"type":"content_block_stop","index":0}`)
			send("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`)
			send("message_stop", `{"type":"message_stop"}`)
		}
	}
	model := newScripted(t, stream("Half an ", true), stream("The whole answer.", false))
	agentID := e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5",
		"retry": map[string]any{"max_attempts": 3, "initial_interval_ms": 300}})
	startLLMWorker(t, model.URL, "")
	listening()
	runID := e.startRun(agentID)
	s := e.follow(runID, "?deltas=true", 0)

	s.until("the first try", func(frame) bool { return s.reply == "Half an " })
	s.until("the reset", is("step.reset"))
	s.until("the end", is("RUN_COMPLETED"))
	if s.reply != "The whole answer." {
		t.Fatalf("reply %q, frames %s", s.reply, s.kinds())
	}
	evs := e.journal(runID)
	if got := replies(t, evs); len(got) != 1 || count(evs, events.StepRetryScheduled) != 1 {
		t.Fatalf("replies %q", got)
	}
	if body := model.body(0); !strings.Contains(body, `"stream":true`) {
		t.Fatalf("request %s", body)
	}
}

// A model server that refuses to stream works with NoStreaming, and only so:
// the reply arrives whole and its token usage is recorded.
func TestStreamingTurnedOff(t *testing.T) {
	for _, off := range []bool{true, false} {
		t.Run(fmt.Sprintf("off=%t", off), func(t *testing.T) {
			drainQueue(t)
			e := newEnv(t)
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				w.Header().Set("Content-Type", "application/json")
				if body["stream"] != nil || body["stream_options"] != nil {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"message":"streaming is not supported"}}`)
					return
				}
				fmt.Fprint(w, `{"id":"1","choices":[{"message":{"role":"assistant","content":"The whole answer."},"finish_reason":"stop"}],
					"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
			}))
			t.Cleanup(model.Close)
			cfg := fastConfig("whole-"+uuid.NewString()[:6], 4)
			cfg.NoStreaming = off
			startLLMWorkerWith(t, cfg, "", model.URL)
			listening()
			runID := e.startRun(e.llmAgent(map[string]any{"model": "openai:gpt-4.1"}))
			s := e.follow(runID, "?deltas=true", 0)
			if !off {
				s.until("the failure", is("RUN_FAILED"))
				return
			}
			s.until("the end", is("RUN_COMPLETED"))
			if s.count("step.delta") != 0 {
				t.Fatalf("frames %s", s.kinds())
			}
			evs := e.journal(runID)
			if got := replies(t, evs); len(got) != 1 || got[0] != "The whole answer." {
				t.Fatalf("replies %q", got)
			}
			for _, ev := range evs {
				if ev.Type == events.StepCompleted && !strings.Contains(string(ev.Payload), `"input_tokens":10`) &&
					!strings.Contains(string(ev.Payload), `"input_tokens": 10`) {
					t.Fatalf("no usage in %s", ev.Payload)
				}
			}
		})
	}
}

// ?from=turn starts at the latest message of a conversation.
func TestStreamFromTurn(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	runID := e.startRun(e.storyAgent(1, map[string]any{"conversation": true}))
	startLLMWorker(t, "", "")
	e.waitStatus(runID, domain.RunWaiting, 10*time.Second)
	if code := e.do("POST", "/v1/runs/"+runID.String()+"/messages", map[string]any{"message": "more"}, nil, nil); code != 200 {
		t.Fatalf("send: %d", code)
	}
	s := e.follow(runID, "?deltas=true&from=turn", 0)
	if f := s.until("an event", func(frame) bool { return true }); f.Event != "MESSAGE_RECEIVED" {
		t.Fatalf("first frame %s", f.Event)
	}
	f := s.until("the reply", is("AGENT_REPLIED"))
	if f.text() != "the second answer" || !strings.HasPrefix(f.text(), s.reply) {
		t.Fatalf("reply %q, shown %q", f.text(), s.reply)
	}
}
