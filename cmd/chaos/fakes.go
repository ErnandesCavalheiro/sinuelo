package main

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ---- fake Anthropic ----
//
// Stateless: the plan comes from the first user message ("plan:a+b,c
// nonce:X"). Each comma-separated group is one reply, asking for all of its
// "+"-separated tools at once; then the model answers with text. Tool ids
// derive from the nonce, so a re-run LLM step asks for the same calls. A
// request that does not carry a result for every call so far, in the order of
// the calls, is refused: the run fails, and the harness reports it.

type fakeModel struct {
	faultRate float64
	mu        sync.Mutex
	stats     map[string]int
}

func (m *fakeModel) count(k string) {
	m.mu.Lock()
	m.stats[k]++
	m.mu.Unlock()
}

func (m *fakeModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Model string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
		http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"bad body"}}`, 400)
		return
	}
	time.Sleep(time.Duration(30+rand.IntN(250)) * time.Millisecond)
	switch roll := rand.Float64(); {
	case roll < m.faultRate/2:
		m.count("overloaded")
		w.Header().Set("retry-after", "1")
		w.WriteHeader(529)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"chaos"}}`)
		return
	case roll < m.faultRate:
		m.count("rate_limited")
		w.WriteHeader(429)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"chaos"}}`)
		return
	}

	first := textOf(req.Messages[0].Content)
	plan, nonce := parsePlan(first)
	turn := 0
	var results []string
	for _, msg := range req.Messages {
		if msg.Role == "assistant" {
			turn++
		}
		var blocks []map[string]any
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b["type"] == "tool_result" {
				id, _ := b["tool_use_id"].(string)
				results = append(results, id)
			}
		}
	}
	done := 0 // calls asked for before this turn
	for _, group := range plan[:min(turn, len(plan))] {
		done += len(group)
	}
	ok := len(results) == done
	for i := 0; ok && i < done; i++ {
		ok = results[i] == fmt.Sprintf("toolu_%s_%d", nonce, i)
	}
	if !ok {
		m.count("bad_history")
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"chaos: tool results missing or out of order"}}`)
		return
	}
	var content any
	stop := "end_turn"
	if turn < len(plan) {
		var blocks []map[string]any
		for i, tool := range plan[turn] {
			input := map[string]any{"id": fmt.Sprintf("%s-%d", nonce, done+i)}
			if tool == "sleep" {
				input = map[string]any{"seconds": 1 + rand.IntN(2)}
			}
			blocks = append(blocks, map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%s_%d", nonce, done+i), "name": tool, "input": input})
		}
		content, stop = blocks, "tool_use"
	} else {
		content = []map[string]any{{"type": "text", "text": fmt.Sprintf("done %s after %d tools", nonce, done)}}
	}
	m.count("ok")
	body, _ := json.Marshal(map[string]any{
		"id": "msg_" + nonce, "type": "message", "role": "assistant", "model": req.Model,
		"content": content, "stop_reason": stop, "stop_sequence": nil,
		"usage": map[string]int{"input_tokens": 200 + 50*done, "output_tokens": 20},
	})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func textOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type, Text string
	}
	_ = json.Unmarshal(raw, &blocks)
	var b strings.Builder
	for _, x := range blocks {
		b.WriteString(x.Text)
	}
	return b.String()
}

func parsePlan(s string) (plan [][]string, nonce string) {
	for _, f := range strings.Fields(s) {
		if v, ok := strings.CutPrefix(f, "plan:"); ok && v != "" {
			for _, group := range strings.Split(v, ",") {
				plan = append(plan, strings.Split(group, "+"))
			}
		}
		if v, ok := strings.CutPrefix(f, "nonce:"); ok {
			nonce = v
		}
	}
	if nonce == "" {
		h := fnv.New32a()
		h.Write([]byte(s))
		nonce = fmt.Sprintf("%x", h.Sum32())
	}
	return plan, nonce
}

// ---- effects server: the outside world the tools change ----
//
// Every effect is recorded in a ledger keyed by idempotency key. Idempotent
// tools dedupe by key, the way a well-behaved API does; non-idempotent ones
// apply every call, so a duplicate call shows up as a duplicate effect.

type effect struct {
	Tool    string
	Applied int
	Output  json.RawMessage
}

type effects struct {
	faultRate  float64
	idempotent map[string]bool
	mu         sync.Mutex
	ledger     map[string]*effect
	stats      map[string]int
}

func (e *effects) count(k string) {
	e.mu.Lock()
	e.stats[k]++
	e.mu.Unlock()
}

func (e *effects) lookup(key string) (*effect, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	x, ok := e.ledger[key]
	if !ok {
		return nil, false
	}
	cp := *x
	return &cp, true
}

func (e *effects) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tool := strings.TrimPrefix(r.URL.Path, "/tool/")
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		http.Error(w, "missing Idempotency-Key", 400)
		return
	}
	roll := rand.Float64()
	if roll < e.faultRate*0.5 { // refused before doing anything
		e.count("not_processed")
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	// Apply first, then answer: a request that arrived has taken effect,
	// whatever happens to the caller afterwards.
	out := json.RawMessage(fmt.Sprintf(`{"ok":true,"tool":%q,"ref":%q}`, tool, "ref_"+key[len(key)-8:]))
	e.mu.Lock()
	x, ok := e.ledger[key]
	if !ok {
		x = &effect{Tool: tool, Output: out}
		e.ledger[key] = x
	}
	if !ok || !e.idempotent[tool] {
		x.Applied++
	}
	out = x.Output
	e.mu.Unlock()

	switch {
	case roll < e.faultRate*0.8: // applied, but the caller sees an error
		e.count("ambiguous_500")
		http.Error(w, "internal error after commit", 500)
		return
	case roll < e.faultRate: // applied, then too slow: caller times out
		e.count("ambiguous_timeout")
		time.Sleep(4 * time.Second)
	default:
		time.Sleep(time.Duration(10+rand.IntN(150)) * time.Millisecond)
	}
	e.count("ok")
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}
