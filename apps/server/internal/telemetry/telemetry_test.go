package telemetry_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caredai/gstor/apps/server/internal/telemetry"
)

func TestMetrics(t *testing.T) {
	tel, err := telemetry.New(t.Context(), telemetry.Config{Version: "test"})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() {
		if err := tel.Shutdown(t.Context()); err != nil {
			t.Errorf("Shutdown() error = %v", err)
		}
	}()
	c, err := tel.Meter.Meter("test").Int64Counter("gstor.test.events")
	if err != nil {
		t.Fatal(err)
	}
	c.Add(t.Context(), 3)

	rec := httptest.NewRecorder()
	tel.Metrics.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, _ := io.ReadAll(rec.Body)
	for _, want := range []string{"gstor_test_events_total{", "} 3\n", "go_goroutines", `service_name="gstor"`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	if tel.Tracer == nil || tel.Propagator == nil {
		t.Error("providers missing")
	}
}

func TestTracing(t *testing.T) {
	tel, err := telemetry.New(t.Context(), telemetry.Config{OTLPEndpoint: "http://127.0.0.1:1/v1/traces", SampleRatio: 1})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	_, span := tel.Tracer.Tracer("test").Start(t.Context(), "op")
	if !span.SpanContext().IsSampled() {
		t.Error("span not sampled")
	}
	span.End()
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	_ = tel.Shutdown(ctx)
}
