package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"

	"github.com/ErnandesCavalheiro/sinuelo/internal/metrics"
	"github.com/ErnandesCavalheiro/sinuelo/internal/observe"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
	"github.com/ErnandesCavalheiro/sinuelo/internal/tracing"
)

// telemetry is what a runtime process exposes about itself.
type telemetry struct {
	reg         *metrics.Registry
	metrics     http.Handler // /metrics, behind the token if any; nil when not served
	metricsAddr string       // its own listener (SINUELO_METRICS_ADDR); then not on the API port
	tracing     string       // where traces go, for the banner; "" when off
	route       func(*http.Request) string
	stop        []func(context.Context) error
}

// setupTelemetry wires metrics and tracing to the journal.
//
//	SINUELO_METRICS=off           no /metrics (on by default on the API port)
//	SINUELO_METRICS_ADDR=:9464    serve /metrics there instead (any mode)
//	SINUELO_METRICS_TOKEN=...     require it as a Bearer token
//	OTEL_EXPORTER_OTLP_ENDPOINT   send traces there (OTLP over HTTP)
//	OTEL_TRACES_EXPORTER=none     ... unless this says not to
func setupTelemetry(ctx context.Context, logger *slog.Logger, st *store.Store, obs *observe.Observer, mode string) (*telemetry, error) {
	t := &telemetry{}
	if !strings.EqualFold(os.Getenv("SINUELO_METRICS"), "off") {
		t.reg = metrics.New()
		t.reg.OnScrape(metrics.Queue(st))
		obs.Hooks = append(obs.Hooks, t.reg.Journal)
		t.metricsAddr = os.Getenv("SINUELO_METRICS_ADDR")
		if mode != "worker" || t.metricsAddr != "" {
			t.metrics = metrics.RequireToken(os.Getenv("SINUELO_METRICS_TOKEN"), t.reg)
		}
	}

	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	if endpoint == "" {
		endpoint = os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	}
	if endpoint != "" && os.Getenv("OTEL_TRACES_EXPORTER") != "none" {
		exp, err := otlptracehttp.New(ctx) // reads the standard OTEL_* variables
		if err != nil {
			return nil, fmt.Errorf("tracing: %w", err)
		}
		res, _ := resource.Merge(resource.Default(), resource.NewWithAttributes(semconv.SchemaURL,
			semconv.ServiceName(serviceName()), semconv.ServiceVersion(version)))
		tp := sdktrace.NewTracerProvider(
			sdktrace.WithBatcher(exp),
			sdktrace.WithResource(res),
			sdktrace.WithIDGenerator(tracing.IDGenerator()),
		)
		obs.Hooks = append(obs.Hooks, tracing.New(tp).Journal)
		t.tracing = endpoint + " (OTLP/HTTP)"
		t.stop = append(t.stop, tp.Shutdown)
		logger.Debug("tracing on", "endpoint", endpoint)
	}
	return t, nil
}

func serviceName() string {
	if s := os.Getenv("OTEL_SERVICE_NAME"); s != "" {
		return s
	}
	return "sinuelo"
}

// wrap counts HTTP requests by route pattern (never by raw path: ids would
// make one series per run).
func (t *telemetry) wrap(h http.Handler) http.Handler {
	if t.reg == nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &codeRecorder{ResponseWriter: w, code: 200}
		h.ServeHTTP(rec, r)
		route := "unmatched"
		if t.route != nil {
			route = t.route(r)
		}
		if strings.HasSuffix(route, "/events") {
			return // SSE streams last minutes; their duration says nothing
		}
		code := fmt.Sprintf("%dxx", rec.code/100)
		t.reg.Add("sinuelo_http_requests_total", "API requests by route and status class.", 1, "route", route, "code", code)
		t.reg.Observe("sinuelo_http_request_duration_seconds", "API request latency.",
			[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 10, 30}, time.Since(start).Seconds(), "route", route)
	})
}

type codeRecorder struct {
	http.ResponseWriter
	code int
}

func (c *codeRecorder) WriteHeader(code int) { c.code = code; c.ResponseWriter.WriteHeader(code) }
func (c *codeRecorder) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (c *codeRecorder) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// apiMetrics is what the API port serves at /metrics, or nil.
func (t *telemetry) apiMetrics() http.Handler {
	if t.metricsAddr != "" {
		return nil
	}
	return t.metrics
}

// serveMetrics runs the separate metrics listener, if configured.
func (t *telemetry) serveMetrics(ctx context.Context, logger *slog.Logger) {
	if t.metricsAddr == "" || t.metrics == nil {
		return
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", t.metrics)
	srv := &http.Server{Addr: t.metricsAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("metrics listener failed", "addr", t.metricsAddr, "err", err)
		}
	}()
}

func (t *telemetry) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, f := range t.stop {
		_ = f(ctx) // flushes spans still in the batch
	}
}
