// Package metrics exposes Sinuelo's numbers in the Prometheus text format.
//
// It is written by hand rather than with the Prometheus client library: the
// runtime needs a handful of counters and histograms, and the text format is
// small and stable. Counters come from the journal (each process counts the
// events it appended, so summing across processes counts each once). Gauges
// that describe shared state, such as the queue, are read from Postgres at
// scrape time, so every process reports the same values.
package metrics

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// Registry holds every metric of one process.
type Registry struct {
	mu       sync.Mutex
	families []*family
	byName   map[string]*family
	gauges   []func(context.Context, *Registry) error
	scrapeMu sync.Mutex
}

type family struct {
	name, help, kind string
	buckets          []float64
	series           map[string]*series
}

type series struct {
	labels string
	value  float64
	counts []uint64 // histogram buckets
	sum    float64
	count  uint64
}

func New() *Registry { return &Registry{byName: map[string]*family{}} }

func (r *Registry) family(name, help, kind string, buckets []float64) *family {
	if f, ok := r.byName[name]; ok {
		return f
	}
	f := &family{name: name, help: help, kind: kind, buckets: buckets, series: map[string]*series{}}
	r.families = append(r.families, f)
	r.byName[name] = f
	return f
}

func (f *family) get(labels []string) *series {
	key := renderLabels(labels)
	s, ok := f.series[key]
	if !ok {
		s = &series{labels: key}
		if f.kind == "histogram" {
			s.counts = make([]uint64, len(f.buckets))
		}
		f.series[key] = s
	}
	return s
}

// Add increases a counter. labels are name, value pairs.
func (r *Registry) Add(name, help string, v float64, labels ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.family(name, help, "counter", nil).get(labels).value += v
}

// Set sets a gauge.
func (r *Registry) Set(name, help string, v float64, labels ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.family(name, help, "gauge", nil).get(labels).value = v
}

// Observe records a value in a histogram.
func (r *Registry) Observe(name, help string, buckets []float64, v float64, labels ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.family(name, help, "histogram", buckets).get(labels)
	for i, b := range buckets {
		if v <= b {
			s.counts[i]++
		}
	}
	s.sum += v
	s.count++
}

// OnScrape registers a function that refreshes gauges before each scrape.
func (r *Registry) OnScrape(f func(context.Context, *Registry) error) {
	r.gauges = append(r.gauges, f)
}

func (r *Registry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// One scrape at a time: the gauge queries are not free.
	r.scrapeMu.Lock()
	defer r.scrapeMu.Unlock()
	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
	defer cancel()
	up := 1.0
	for _, g := range r.gauges {
		if err := g(ctx, r); err != nil {
			up = 0
		}
	}
	r.Set("sinuelo_database_up", "1 if the last scrape could read the database.", up)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	r.Write(w)
}

// Write renders every metric in the Prometheus text format.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fams := append([]*family(nil), r.families...)
	sort.Slice(fams, func(i, j int) bool { return fams[i].name < fams[j].name })
	var b strings.Builder
	for _, f := range fams {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", f.name, f.help, f.name, f.kind)
		keys := make([]string, 0, len(f.series))
		for k := range f.series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := f.series[k]
			if f.kind != "histogram" {
				fmt.Fprintf(&b, "%s%s %s\n", f.name, wrap(s.labels), num(s.value))
				continue
			}
			for i, le := range f.buckets {
				fmt.Fprintf(&b, "%s_bucket%s %d\n", f.name, wrap(join(s.labels, `le="`+num(le)+`"`)), s.counts[i])
			}
			fmt.Fprintf(&b, "%s_bucket%s %d\n", f.name, wrap(join(s.labels, `le="+Inf"`)), s.count)
			fmt.Fprintf(&b, "%s_sum%s %s\n", f.name, wrap(s.labels), num(s.sum))
			fmt.Fprintf(&b, "%s_count%s %d\n", f.name, wrap(s.labels), s.count)
		}
	}
	_, _ = io.WriteString(w, b.String())
}

func renderLabels(kv []string) string {
	var parts []string
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, kv[i]+`="`+escape(kv[i+1])+`"`)
	}
	return strings.Join(parts, ",")
}

func escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

func join(a, b string) string {
	if a == "" {
		return b
	}
	return a + "," + b
}

func wrap(s string) string {
	if s == "" {
		return ""
	}
	return "{" + s + "}"
}

func num(v float64) string {
	if math.IsInf(v, 1) {
		return "+Inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

var (
	// Step durations: from a fast model reply to a slow tool.
	durationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300}
	runBuckets      = []float64{1, 5, 15, 60, 300, 900, 3600, 4 * 3600, 24 * 3600}
)

// Journal is an observe.Observer hook: it turns journal events into metrics.
func (r *Registry) Journal(a store.Appended, agent string) {
	if agent == "" {
		agent = "unknown"
	}
	for _, e := range a.Events {
		switch e.Type {
		case events.RunCreated:
			r.Add("sinuelo_runs_started_total", "Runs created.", 1, "agent", agent)
		case events.RunCompleted, events.RunFailed, events.RunCancelled:
			status := strings.TrimPrefix(string(e.Type), "RUN_")
			r.Add("sinuelo_runs_finished_total", "Runs that reached a final status.", 1, "agent", agent, "status", status)
			if !a.State.CreatedAt.IsZero() {
				r.Observe("sinuelo_run_duration_seconds", "Wall time from creation to a final status, waits included.",
					runBuckets, e.CreatedAt.Sub(a.State.CreatedAt).Seconds(), "agent", agent, "status", status)
			}
		case events.RunSuspended:
			p, _ := events.Decode[events.ReasonPayload](e)
			r.Add("sinuelo_runs_suspended_total", "Runs that stopped to wait for a person.", 1, "agent", agent, "reason", p.Reason)
		case events.RunRecovered:
			r.Add("sinuelo_runs_recovered_total", "Runs taken over after their worker stopped responding.", 1, "agent", agent)
		case events.StepCompleted, events.StepFailed, events.StepUnknown:
			r.step(a, agent, e)
		case events.StepRetryScheduled:
			p, _ := events.Decode[events.StepRetryScheduledPayload](e)
			kind, name := "unknown", ""
			if st, ok := a.State.Step(p.StepKey); ok {
				kind, name = string(st.Type), st.Name
			}
			r.Add("sinuelo_step_retries_total", "Step attempts that failed and were scheduled again.", 1,
				"agent", agent, "type", kind, "name", name, "code", p.Error.Code)
		}
	}
}

func (r *Registry) step(a store.Appended, agent string, e events.Event) {
	type stepRef struct {
		StepKey string        `json:"step_key"`
		Usage   *events.Usage `json:"usage"`
	}
	ref, _ := events.Decode[stepRef](e)
	st, ok := a.State.Step(ref.StepKey)
	if !ok {
		return
	}
	outcome := map[events.Type]string{events.StepCompleted: "completed", events.StepFailed: "failed", events.StepUnknown: "unknown"}[e.Type]
	labels := []string{"agent", agent, "type", string(st.Type), "name", st.Name, "outcome", outcome}
	r.Add("sinuelo_steps_total", "Steps that finished, by outcome. unknown = may or may not have happened.", 1, labels...)
	if st.StartedAt != nil {
		r.Observe("sinuelo_step_duration_seconds", "Time a step's last attempt took.", durationBuckets,
			e.CreatedAt.Sub(*st.StartedAt).Seconds(), labels...)
	}
	if u := ref.Usage; u != nil && u.Model != "" {
		r.Add("sinuelo_llm_tokens_total", "Model tokens, by direction.", float64(u.InputTokens), "agent", agent, "model", u.Model, "direction", "input")
		r.Add("sinuelo_llm_tokens_total", "Model tokens, by direction.", float64(u.OutputTokens), "agent", agent, "model", u.Model, "direction", "output")
		// Part of direction="input" above, so it has a name of its own.
		for _, c := range []struct {
			cache string
			n     int
		}{{"read", u.CacheReadTokens}, {"write", u.CacheWriteTokens}} {
			if c.n > 0 {
				r.Add("sinuelo_llm_cached_tokens_total", "Input tokens read from or written to the provider's prompt cache.",
					float64(c.n), "agent", agent, "model", u.Model, "cache", c.cache)
			}
		}
		r.Add("sinuelo_llm_cost_usd_total", "Estimated model spend in US dollars.", u.CostUSD, "agent", agent, "model", u.Model)
	}
}

// Queue reports shared state from Postgres; registered with OnScrape.
func Queue(st *store.Store) func(context.Context, *Registry) error {
	return func(ctx context.Context, r *Registry) error {
		q, err := st.QueueStats(ctx)
		if err != nil {
			return err
		}
		for _, status := range []string{"PENDING", "RUNNING", "WAITING", "SUSPENDED"} {
			r.Set("sinuelo_runs", "Runs not yet finished, by status (all tenants).", float64(q.Runs[status]), "status", status)
		}
		r.Set("sinuelo_runs_ready", "Runs a worker could pick up now.", float64(q.Ready))
		r.Set("sinuelo_oldest_ready_run_seconds", "How long the oldest ready run has waited for a worker.", q.OldestReady.Seconds())
		r.Set("sinuelo_approvals_pending", "Tool calls waiting for a person's decision.", float64(q.Approvals))
		r.Set("sinuelo_steps_unknown", "Steps whose outcome a person must reconcile.", float64(q.Unknown))
		r.Set("sinuelo_tasks_pending", "Tool calls waiting for a tool worker.", float64(q.Tasks))
		r.Set("sinuelo_workers_active", "Workers with a heartbeat in the last minute.", float64(q.Workers))
		return nil
	}
}
