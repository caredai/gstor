package admin

import (
	"context"
	"iter"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/jobs"
	adminv1 "github.com/caredai/gstor/libs/proto/gen/go/gstor/admin/v1"
	"github.com/caredai/gstor/libs/proto/gen/go/gstor/admin/v1/adminv1connect"
)

// JobQueue is the job queue the maintenance service inspects and fills.
type JobQueue interface {
	Stats(ctx context.Context) ([]jobs.QueueStats, error)
	Replay(ctx context.Context, queue string, limit int) (replayed, conflicts int, err error)
	Insert(ctx context.Context, jobs ...core.Job) error
}

// Maintenance implements MaintenanceService.
type Maintenance struct {
	// Queue is the job queue.
	Queue JobQueue
	// Tenant returns a tenant, or an error with CodeTenantNotFound.
	Tenant func(ctx context.Context, id string) (core.Tenant, error)
	// Lifecycle reports whether the server runs lifecycles.
	Lifecycle bool
	// Outdated yields the tenants to migrate; nil on a single-tenant
	// server.
	Outdated func(ctx context.Context) iter.Seq2[string, error]
	// IcebergReclaim reports whether the server reclaims Iceberg shard
	// slots: a multi-tenant server with an Iceberg catalog.
	IcebergReclaim bool
}

var _ adminv1connect.MaintenanceServiceHandler = (*Maintenance)(nil)

// GetQueueStats implements MaintenanceService.
func (m *Maintenance) GetQueueStats(ctx context.Context, _ *adminv1.GetQueueStatsRequest) (*adminv1.GetQueueStatsResponse, error) {
	stats, err := m.Queue.Stats(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*adminv1.QueueStats, len(stats))
	for i, s := range stats {
		out[i] = adminv1.QueueStats_builder{
			Queue: &s.Queue, Available: &s.Available, Scheduled: &s.Scheduled,
			Running: &s.Running, Retryable: &s.Retryable, Discarded: &s.Discarded,
		}.Build()
	}
	return adminv1.GetQueueStatsResponse_builder{Queues: out}.Build(), nil
}

// ReplayDeadLetters implements MaintenanceService.
func (m *Maintenance) ReplayDeadLetters(ctx context.Context, req *adminv1.ReplayDeadLettersRequest) (*adminv1.ReplayDeadLettersResponse, error) {
	if !slices.Contains(jobs.Queues, req.GetQueue()) {
		return nil, connect.NewError(connect.CodeNotFound, "queue "+req.GetQueue()+" not found")
	}
	replayed, conflicts, err := m.Queue.Replay(ctx, req.GetQueue(), int(req.GetLimit()))
	if err != nil {
		return nil, err
	}
	return adminv1.ReplayDeadLettersResponse_builder{Replayed: i32(replayed), Conflicts: i32(conflicts)}.Build(), nil
}

// RunLifecycle implements MaintenanceService.
func (m *Maintenance) RunLifecycle(ctx context.Context, req *adminv1.RunLifecycleRequest) (*adminv1.RunLifecycleResponse, error) {
	if !m.Lifecycle {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "lifecycle runs are disabled on this server")
	}
	var scheduled, disabled, missing []string
	seen := map[string]bool{}
	for _, id := range req.GetTenantIds() {
		if seen[id] {
			continue
		}
		seen[id] = true
		t, err := m.Tenant(ctx, id)
		switch {
		case core.HasCode(err, core.CodeTenantNotFound):
			missing = append(missing, id)
		case err != nil:
			return nil, err
		case !t.Features.LifecycleAPIAvailable:
			disabled = append(disabled, id)
		default:
			scheduled = append(scheduled, id)
		}
	}
	wakes := make([]core.Job, len(scheduled))
	for i, id := range scheduled {
		wakes[i] = core.LifecycleWakeJob{Tenant: id}
	}
	if len(wakes) > 0 {
		if err := m.Queue.Insert(ctx, wakes...); err != nil {
			return nil, err
		}
	}
	out := adminv1.RunLifecycleResponse_builder{
		ScheduledTenantIds: scheduled, DisabledTenantIds: disabled, MissingTenantIds: missing,
	}.Build()
	switch {
	case len(scheduled) > 0:
		return out, nil
	case len(disabled) > 0:
		return nil, connect.NewError(connect.CodeFailedPrecondition, "no tenant has the lifecycle feature")
	default:
		return nil, connect.NewError(connect.CodeNotFound, "no tenant found")
	}
}

// migrateBatch is how many migration jobs one insert queues.
const migrateBatch = 500

// MigrateTenants implements MaintenanceService.
func (m *Maintenance) MigrateTenants(ctx context.Context, _ *adminv1.MigrateTenantsRequest) (*adminv1.MigrateTenantsResponse, error) {
	if m.Outdated == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "a single-tenant server migrates its database on start")
	}
	var (
		batch []core.Job
		n     int
	)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := m.Queue.Insert(ctx, batch...); err != nil {
			return err
		}
		n += len(batch)
		batch = batch[:0]
		return nil
	}
	for id, err := range m.Outdated(ctx) {
		if err != nil {
			return nil, err
		}
		batch = append(batch, core.TenantMigrateJob{Tenant: id})
		if len(batch) == migrateBatch {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return adminv1.MigrateTenantsResponse_builder{Scheduled: i32(n)}.Build(), nil
}

// ReclaimIcebergShardSlots implements MaintenanceService.
func (m *Maintenance) ReclaimIcebergShardSlots(ctx context.Context, req *adminv1.ReclaimIcebergShardSlotsRequest) (*adminv1.ReclaimIcebergShardSlotsResponse, error) {
	if !m.IcebergReclaim {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "only a multi-tenant server with an Iceberg catalog reclaims shard slots")
	}
	job := core.IcebergReclaimJob{
		RunID: core.NewUUID(), DryRun: !req.HasDryRun() || req.GetDryRun(),
		Tenant: req.GetTenantId(), Shard: req.GetShardId(), After: strings.ToLower(req.GetAfterReservationId()),
	}
	if err := m.Queue.Insert(ctx, job); err != nil {
		return nil, err
	}
	return adminv1.ReclaimIcebergShardSlotsResponse_builder{RunId: &job.RunID, DryRun: &job.DryRun}.Build(), nil
}
