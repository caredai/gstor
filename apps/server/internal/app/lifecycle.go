package app

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/caredai/gstor/apps/server/internal/tenancy"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
)

// lifecycleRunner runs bucket lifecycles for the job workers and counts
// their outcomes.
type lifecycleRunner struct {
	tenants tenancy.Resolver
	list    func(context.Context) ([]string, error)
	backend core.Backend
	storage storage.Config
	cfg     storage.LifecycleConfig
	now     func() time.Time

	runs     metric.Int64Counter
	versions metric.Int64Counter
	bytes    metric.Int64Counter
}

func newLifecycleRunner(mp metric.MeterProvider) (*lifecycleRunner, error) {
	m := mp.Meter("github.com/caredai/gstor/apps/server")
	l := &lifecycleRunner{}
	var err error
	if l.runs, err = m.Int64Counter("gstor.lifecycle.runs",
		metric.WithDescription("Lifecycle bucket runs by outcome.")); err != nil {
		return nil, fmt.Errorf("app: lifecycle metrics: %w", err)
	}
	if l.versions, err = m.Int64Counter("gstor.lifecycle.deleted_versions",
		metric.WithDescription("Noncurrent versions and delete markers expired by completed runs.")); err != nil {
		return nil, fmt.Errorf("app: lifecycle metrics: %w", err)
	}
	if l.bytes, err = m.Int64Counter("gstor.lifecycle.deleted_bytes", metric.WithUnit("By"),
		metric.WithDescription("Bytes of the versions expired by completed runs.")); err != nil {
		return nil, fmt.Errorf("app: lifecycle metrics: %w", err)
	}
	return l, nil
}

func (l *lifecycleRunner) service(ctx context.Context, tenantID string) (*storage.Service, error) {
	t, err := l.tenants.Tenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return storage.New(t.Service(), l.backend, t.Tenant, l.storage, storage.WithClock(l.now)), nil
}

func (l *lifecycleRunner) Tenants(ctx context.Context) ([]string, error) { return l.list(ctx) }

func (l *lifecycleRunner) DueBuckets(ctx context.Context, tenantID string, limit int) ([]string, time.Time, error) {
	svc, err := l.service(ctx, tenantID)
	if core.CodeOf(err) == core.CodeTenantNotFound {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	return svc.DueLifecycleBuckets(ctx, limit)
}

func (l *lifecycleRunner) RunBucket(ctx context.Context, tenantID, bucketID string) (bool, time.Time, error) {
	svc, err := l.service(ctx, tenantID)
	if core.CodeOf(err) == core.CodeTenantNotFound {
		return false, time.Time{}, nil
	}
	if err != nil {
		return false, time.Time{}, err
	}
	run, err := svc.RunLifecycle(ctx, bucketID, l.cfg)
	outcome := run.Outcome
	if err != nil {
		outcome = storage.LifecycleFailed
	}
	l.runs.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", string(outcome))))
	if run.Outcome == storage.LifecycleCompleted {
		c := run.Counters
		l.versions.Add(ctx, c.ObjectVersionsDeleted, metric.WithAttributes(attribute.Bool("delete_marker", false)))
		l.versions.Add(ctx, c.DeleteMarkersDeleted, metric.WithAttributes(attribute.Bool("delete_marker", true)))
		l.bytes.Add(ctx, c.BytesDeleted)
	}
	return run.Again, run.NextRunAt, err
}
