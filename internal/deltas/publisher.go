package deltas

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Publisher is a worker's end. Writing never waits for the database: one
// goroutine sends what every attempt has gathered, in one statement, at most
// once per Interval. A run nobody watches costs a copy of its text in memory.
type Publisher struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	kick chan struct{}

	mu      sync.Mutex
	watched map[uuid.UUID]time.Time // until when
	open    map[*attempt]bool
}

type attempt struct {
	runID uuid.UUID
	key   string
	seq   int64
	text  strings.Builder
	sent  int
	done  bool
}

func NewPublisher(pool *pgxpool.Pool, log *slog.Logger) *Publisher {
	return &Publisher{pool: pool, log: log, kick: make(chan struct{}, 1),
		watched: map[uuid.UUID]time.Time{}, open: map[*attempt]bool{}}
}

// Open starts the text of one attempt; see engine.Deltas.
func (p *Publisher) Open(runID uuid.UUID, stepKey string, seq int64) (write func(string), done func()) {
	a := &attempt{runID: runID, key: stepKey, seq: seq}
	p.mu.Lock()
	p.open[a] = true
	p.mu.Unlock()
	write = func(text string) {
		p.mu.Lock()
		a.text.WriteString(strings.ToValidUTF8(text, "\uFFFD")) // offsets must survive JSON
		watched := p.watching(a.runID)
		p.mu.Unlock()
		if watched {
			p.wake()
		}
	}
	// What is not sent yet still goes out, then the attempt is forgotten.
	done = func() {
		p.mu.Lock()
		a.done = true
		p.mu.Unlock()
		p.wake()
	}
	return write, done
}

// Watch handles a notification on WatchChannel.
func (p *Publisher) Watch(payload string) {
	w, ok := decode[watch](payload)
	if !ok {
		return
	}
	p.mu.Lock()
	now := time.Now()
	for id, until := range p.watched {
		if now.After(until) {
			delete(p.watched, id)
		}
	}
	p.watched[w.RunID] = now.Add(watchTTL)
	if w.Resync {
		for a := range p.open {
			if a.runID == w.RunID {
				a.sent = 0
			}
		}
	}
	p.mu.Unlock()
	p.wake()
}

func (p *Publisher) watching(runID uuid.UUID) bool { return time.Now().Before(p.watched[runID]) }

func (p *Publisher) wake() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// Run sends until ctx ends.
func (p *Publisher) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.kick:
		}
		payloads := p.collect()
		if len(payloads) == 0 {
			continue
		}
		// The first text after a quiet spell went out at once; what follows
		// waits, so that the database sees batches.
		_, err := p.pool.Exec(ctx, `SELECT pg_notify($1, x) FROM unnest($2::text[]) AS x`, Channel, payloads)
		if err != nil && ctx.Err() == nil {
			p.log.Debug("deltas not published", "err", err) // the reply itself is unaffected
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(Interval):
		}
	}
}

// collect takes what is waiting to be sent.
func (p *Publisher) collect() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for a := range p.open {
		if p.watching(a.runID) {
			for text := a.text.String(); a.sent < len(text); {
				n := chunkLen(text[a.sent:])
				b, _ := json.Marshal(Delta{RunID: a.runID, StepKey: a.key, Seq: a.seq,
					Offset: a.sent, Text: text[a.sent : a.sent+n]})
				out = append(out, string(b))
				a.sent += n
			}
		}
		if a.done {
			delete(p.open, a)
		}
	}
	return out
}

// chunkLen is how much of s fits in one notification, ending between runes.
func chunkLen(s string) int {
	if len(s) <= maxText {
		return len(s)
	}
	n := maxText
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}
