package app

import (
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"

	"github.com/caredai/gstor/apps/server/internal/telemetry"
)

// setupTelemetry creates the providers and the database tracer, and
// shuts the providers down last on Close.
func (a *App) setupTelemetry(ctx context.Context) error {
	version := ""
	if info, ok := debug.ReadBuildInfo(); ok {
		version = info.Main.Version
	}
	tel, err := telemetry.New(ctx, telemetry.Config{
		Version: version, OTLPEndpoint: a.cfg.TelemetryOTLPEndpoint, SampleRatio: a.cfg.TelemetryTraceSampleRatio,
	})
	if err != nil {
		return fmt.Errorf("app: %w", err)
	}
	a.tel = tel
	a.closers = append(a.closers, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tel.Shutdown(ctx); err != nil {
			a.logger.Error("shut down telemetry", "error", err)
		}
	})
	a.pgTracer = otelpgx.NewTracer(otelpgx.WithTracerProvider(tel.Tracer), otelpgx.WithMeterProvider(tel.Meter))
	return nil
}

// openPool opens a traced pool whose statistics are exported under the
// gstor.pool attribute name, and closes it on Close.
func (a *App) openPool(ctx context.Context, name, url string, maxConns int) (*pgxpool.Pool, error) {
	pool, err := openPool(ctx, url, maxConns, a.pgTracer)
	if err != nil {
		return nil, err
	}
	a.closers = append(a.closers, pool.Close)
	if err := otelpgx.RecordStats(pool, otelpgx.WithStatsMeterProvider(a.tel.Meter),
		otelpgx.WithStatsAttributes(attribute.String("gstor.pool", name))); err != nil {
		return nil, fmt.Errorf("app: record %s pool statistics: %w", name, err)
	}
	return pool, nil
}

// instrument traces and measures the requests of a port, except health
// checks and metric scrapes.
func (a *App) instrument(h http.Handler, port string) http.Handler {
	return otelhttp.NewHandler(h, port,
		otelhttp.WithTracerProvider(a.tel.Tracer),
		otelhttp.WithMeterProvider(a.tel.Meter),
		otelhttp.WithPropagators(a.tel.Propagator),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return port + " " + r.Method }),
		otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" && r.URL.Path != "/metrics" }),
	)
}
