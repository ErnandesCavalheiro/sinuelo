package deltas

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Every notification fits Postgres's limit, whatever the text, and the
// pieces add up to it; a run nobody watches sends nothing.
func TestPublisherChunks(t *testing.T) {
	p := NewPublisher(nil, slog.Default())
	run := uuid.New()
	write, done := p.Open(run, "llm:1", 3)
	text := strings.Repeat("a\x00<é✓\n\"", 3000) + strings.Repeat("\x01", 5000)
	write(text)
	if got := p.collect(); got != nil {
		t.Fatalf("unwatched run published %d notifications", len(got))
	}
	b, _ := json.Marshal(watch{RunID: run})
	p.Watch(string(b))
	check := func() {
		t.Helper()
		var got strings.Builder
		for _, payload := range p.collect() {
			d, ok := decode[Delta](payload)
			if !ok || len(payload) >= 8000 || d.Offset != got.Len() || d.Seq != 3 {
				t.Fatalf("payload of %d bytes: %+v", len(payload), d)
			}
			got.WriteString(d.Text)
		}
		if got.String() != text {
			t.Fatalf("got %d bytes of %d", got.Len(), len(text))
		}
	}
	check()
	if got := p.collect(); got != nil {
		t.Fatal("sent twice")
	}
	b, _ = json.Marshal(watch{RunID: run, Resync: true})
	p.Watch(string(b))
	done()
	check() // what is left goes out after done
	if len(p.open) != 0 {
		t.Fatal("attempt kept")
	}
}
