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
	"go.opentelemetry.io/otel/metric"

	"github.com/caredai/gstor/apps/server/internal/telemetry"
	"github.com/caredai/gstor/libs/store/control"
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

// measureTenantCache exports the counters of the tenant cache.
func (a *App) measureTenantCache() error {
	m := a.tel.Meter.Meter("github.com/caredai/gstor/apps/server")
	lookups, err := m.Int64ObservableCounter("gstor.tenant_cache.lookups", metric.WithDescription(
		"Tenant cache lookups by entry kind and outcome: hit, miss (loaded from the control database) or shared (waited for another lookup's load)."))
	if err != nil {
		return fmt.Errorf("app: tenant cache metrics: %w", err)
	}
	loadErrors, err := m.Int64ObservableCounter("gstor.tenant_cache.load_errors",
		metric.WithDescription("Tenant cache loads from the control database that failed, by entry kind."))
	if err != nil {
		return fmt.Errorf("app: tenant cache metrics: %w", err)
	}
	invalidations, err := m.Int64ObservableCounter("gstor.tenant_cache.invalidations",
		metric.WithDescription("Tenant cache invalidations: of one tenant (scope tenant) or of every tenant (scope all)."))
	if err != nil {
		return fmt.Errorf("app: tenant cache metrics: %w", err)
	}
	entries, err := m.Int64ObservableGauge("gstor.tenant_cache.entries",
		metric.WithDescription("Entries in the tenant cache, by entry kind."))
	if err != nil {
		return fmt.Errorf("app: tenant cache metrics: %w", err)
	}
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		s := a.cache.Stats()
		for _, e := range []struct {
			kind string
			st   control.EntryStats
		}{{"tenant", s.Tenants}, {"credential", s.Credentials}, {"signing_keys", s.SigningKeys}} {
			kind := attribute.String("entry", e.kind)
			for outcome, n := range map[string]uint64{"hit": e.st.Hits, "miss": e.st.Misses, "shared": e.st.Shared} {
				o.ObserveInt64(lookups, int64(n), metric.WithAttributes(kind, attribute.String("outcome", outcome))) //nolint:gosec // counts stay far below 2^63
			}
			o.ObserveInt64(loadErrors, int64(e.st.Errors), metric.WithAttributes(kind)) //nolint:gosec // counts stay far below 2^63
			o.ObserveInt64(entries, int64(e.st.Entries), metric.WithAttributes(kind))
		}
		o.ObserveInt64(invalidations, int64(s.Invalidations), metric.WithAttributes(attribute.String("scope", "tenant"))) //nolint:gosec // counts stay far below 2^63
		o.ObserveInt64(invalidations, int64(s.Clears), metric.WithAttributes(attribute.String("scope", "all")))           //nolint:gosec // counts stay far below 2^63
		return nil
	}, lookups, loadErrors, invalidations, entries)
	if err != nil {
		return fmt.Errorf("app: tenant cache metrics: %w", err)
	}
	return nil
}
