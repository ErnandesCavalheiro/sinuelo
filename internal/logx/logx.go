// Package logx sets up Sinuelo's logging: JSON for machines, a readable,
// colored timeline for people at a terminal.
//
// SINUELO_LOG_FORMAT = auto (default) | pretty | json
// SINUELO_LOG_LEVEL  = debug | info (default) | warn | error
// NO_COLOR           = any value disables colors (https://no-color.org)
package logx

import (
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// Options configures New.
type Options struct {
	Format string // auto | pretty | json
	Level  string // debug | info | warn | error
	Color  *bool  // nil: decide from the environment
}

// FromEnv reads the options from SINUELO_LOG_FORMAT, SINUELO_LOG_LEVEL and NO_COLOR.
func FromEnv() Options {
	o := Options{Format: os.Getenv("SINUELO_LOG_FORMAT"), Level: os.Getenv("SINUELO_LOG_LEVEL")}
	if _, ok := os.LookupEnv("NO_COLOR"); ok {
		no := false
		o.Color = &no
	}
	return o
}

// New returns a logger writing to f. In auto mode it is pretty when f is a
// terminal and JSON otherwise (files, pipes, log collectors).
func New(f *os.File, o Options) *slog.Logger {
	level := ParseLevel(o.Level)
	if !o.Pretty(f) {
		return slog.New(slog.NewJSONHandler(f, &slog.HandlerOptions{Level: level, ReplaceAttr: dropDisplay}))
	}
	color := IsTerminal(f) && EnableVT(f)
	if o.Color != nil {
		color = *o.Color
	}
	return slog.New(NewPretty(f, level, color))
}

// dropDisplay removes attributes that only steer the pretty renderer.
func dropDisplay(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && (a.Key == "symbol" || a.Key == "tone") {
		return slog.Attr{}
	}
	return a
}

// Pretty reports whether output to f should be for people rather than machines.
func (o Options) Pretty(f *os.File) bool {
	return o.Format == "pretty" || ((o.Format == "" || o.Format == "auto") && IsTerminal(f))
}

func ParseLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	return slog.LevelInfo
}

// IsTerminal reports whether f is an interactive terminal.
func IsTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// ---- pretty handler ----

// Pretty renders records as one aligned line each. Records that carry a
// "run_id" are drawn as a timeline entry for that run, with a stable color
// per run so concurrent runs are easy to tell apart.
type Pretty struct {
	mu    *sync.Mutex
	w     io.Writer
	level slog.Leveler
	color bool
	attrs []slog.Attr
	group string
}

func NewPretty(w io.Writer, level slog.Leveler, color bool) *Pretty {
	return &Pretty{mu: &sync.Mutex{}, w: w, level: level, color: color}
}

func (h *Pretty) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level.Level() }

func (h *Pretty) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append(append([]slog.Attr{}, h.attrs...), as...)
	return &c
}

func (h *Pretty) WithGroup(name string) slog.Handler {
	c := *h
	c.group = name
	return &c
}

// Attributes that are context, not content: kept in JSON, hidden here.
var hidden = map[string]bool{"tenant_id": true, "worker_id": true, "fencing_token": true, "event": true,
	"symbol": true, "tone": true, "subject": true, "agent": true, "detail": true}

func (h *Pretty) Handle(_ context.Context, r slog.Record) error {
	kv := map[string]slog.Value{}
	var order []string
	add := func(a slog.Attr) {
		if a.Key == "" {
			return
		}
		if _, seen := kv[a.Key]; !seen {
			order = append(order, a.Key)
		}
		kv[a.Key] = a.Value.Resolve()
	}
	for _, a := range h.attrs {
		add(a)
	}
	r.Attrs(func(a slog.Attr) bool { add(a); return true })

	var b strings.Builder
	b.WriteString(h.paint(dim, r.Time.Format("15:04:05")))
	b.WriteString("  ")

	if run, ok := kv["run_id"]; ok {
		id := run.String()
		b.WriteString(h.paint(runColor(id), ShortID(id)))
		b.WriteString("  ")
		subject := ""
		if v, ok := kv["subject"]; ok {
			subject = v.String()
		} else if v, ok := kv["agent"]; ok {
			subject = v.String()
		}
		b.WriteString(pad(subject, 22))
		b.WriteString(" ")
		sym, tone := "•", toneFor(r.Level)
		if v, ok := kv["symbol"]; ok {
			sym = v.String()
		}
		if v, ok := kv["tone"]; ok {
			tone = v.String()
		}
		b.WriteString(h.paint(tone, sym+" "+r.Message))
		if v, ok := kv["detail"]; ok && v.String() != "" {
			b.WriteString(h.paint(dim, " · "+v.String()))
		}
		// Timeline lines already say everything in words; their structured
		// fields are for JSON consumers. Only an error is added.
		if v, ok := kv["err"]; ok {
			b.WriteString("  " + h.paint(red, formatValue(v)))
		}
	} else {
		b.WriteString(h.levelTag(r.Level))
		b.WriteString(" ")
		b.WriteString(r.Message)
		if v, ok := kv["detail"]; ok && v.String() != "" {
			b.WriteString(h.paint(dim, " · "+v.String()))
		}
		h.rest(&b, kv, order, nil)
	}
	b.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

// rest prints the remaining attributes as dim key=value pairs; errors in red.
func (h *Pretty) rest(b *strings.Builder, kv map[string]slog.Value, order []string, skip map[string]bool) {
	for _, k := range order {
		if hidden[k] || skip[k] {
			continue
		}
		v := kv[k]
		s := formatValue(v)
		if k == "err" || k == "error" {
			b.WriteString("  " + h.paint(red, s))
			continue
		}
		b.WriteString(h.paint(dim, "  "+k+"="+s))
	}
}

func formatValue(v slog.Value) string {
	switch v.Kind() {
	case slog.KindDuration:
		return HumanDuration(v.Duration())
	case slog.KindFloat64:
		return fmt.Sprintf("%.4g", v.Float64())
	case slog.KindTime:
		return v.Time().Format("15:04:05")
	}
	s := v.String()
	if strings.ContainsAny(s, " \t\n") {
		return fmt.Sprintf("%q", s)
	}
	return s
}

func (h *Pretty) levelTag(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return h.paint(red, "error")
	case l >= slog.LevelWarn:
		return h.paint(yellow, "warn ")
	case l >= slog.LevelInfo:
		return h.paint(cyan, "info ")
	}
	return h.paint(dim, "debug")
}

func toneFor(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return red
	case l >= slog.LevelWarn:
		return yellow
	}
	return ""
}

// ---- colors ----

const (
	reset   = "\x1b[0m"
	dim     = "\x1b[2m"
	bold    = "\x1b[1m"
	red     = "\x1b[31m"
	green   = "\x1b[32m"
	yellow  = "\x1b[33m"
	blue    = "\x1b[34m"
	magenta = "\x1b[35m"
	cyan    = "\x1b[36m"
)

// Tones the observer can ask for by name.
var Tones = map[string]string{"ok": green, "done": bold + green, "warn": yellow, "bad": red, "info": cyan,
	"wait": magenta, "muted": dim, "": ""}

var runPalette = []string{"\x1b[36m", "\x1b[35m", "\x1b[34m", "\x1b[33m", "\x1b[32m", "\x1b[96m", "\x1b[95m", "\x1b[94m", "\x1b[93m", "\x1b[92m"}

func runColor(id string) string {
	f := fnv.New32a()
	f.Write([]byte(id))
	return runPalette[f.Sum32()%uint32(len(runPalette))]
}

func (h *Pretty) paint(code, s string) string {
	if c, ok := Tones[code]; ok {
		code = c
	}
	if !h.color || code == "" || s == "" {
		return s
	}
	return code + s + reset
}

// ---- helpers shared with the CLI ----

// ShortID is how runs are shown to people: the last 8 hex digits. The
// beginning of a UUIDv7 is a timestamp, so runs created together share it.
func ShortID(id string) string {
	id = strings.ReplaceAll(id, "-", "")
	if len(id) <= 8 {
		return id
	}
	return id[len(id)-8:]
}

func pad(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s + strings.Repeat(" ", n-len(r))
}

// HumanDuration prints 850ms, 1.2s, 3m05s, 2h10m.
func HumanDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute && d%time.Second == 0:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}
