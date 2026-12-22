package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ErnandesCavalheiro/sinuelo/internal/observe"
)

// Where /metrics is served: the API port by default, and only the separate
// listener once one is configured.
func TestMetricsPlacement(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, c := range []struct {
		name, mode, off, addr, token string
		onAPI, served                bool
	}{
		{name: "default", mode: "server", onAPI: true, served: true},
		{name: "own address", mode: "server", addr: "127.0.0.1:0", served: true},
		{name: "token", mode: "server", token: "x", onAPI: true, served: true},
		{name: "worker with address", mode: "worker", addr: "127.0.0.1:0", served: true},
		{name: "worker without", mode: "worker"},
		{name: "off", mode: "server", off: "off"},
	} {
		t.Setenv("SINUELO_METRICS", c.off)
		t.Setenv("SINUELO_METRICS_ADDR", c.addr)
		t.Setenv("SINUELO_METRICS_TOKEN", c.token)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		tel, err := setupTelemetry(context.Background(), logger, nil, &observe.Observer{}, c.mode)
		if err != nil {
			t.Fatal(err)
		}
		if (tel.apiMetrics() != nil) != c.onAPI || (tel.metrics != nil) != c.served {
			t.Errorf("%s: onAPI=%v served=%v", c.name, tel.apiMetrics() != nil, tel.metrics != nil)
		}
		if c.token != "" {
			w := httptest.NewRecorder()
			tel.apiMetrics().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
			if w.Code != http.StatusUnauthorized {
				t.Errorf("%s: without the token: %d", c.name, w.Code)
			}
		}
	}
}
