package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/naming"
)

// webhookWorker delivers object events.
type webhookWorker struct {
	river.WorkerDefaults[core.WebhookJob]
	deps   Deps
	logger *slog.Logger
}

func (w *webhookWorker) NextRetry(j *river.Job[core.WebhookJob]) time.Time {
	return defaultBackoff.next(time.Now(), j.Attempt)
}

func (w *webhookWorker) Timeout(*river.Job[core.WebhookJob]) time.Duration { return 30 * time.Second }

func (w *webhookWorker) Work(ctx context.Context, j *river.Job[core.WebhookJob]) error {
	a := j.Args
	if w.deps.Sender == nil {
		return nil
	}
	tenant, _, err := w.deps.Tenants.Open(ctx, a.Tenant)
	if err != nil {
		return fmt.Errorf("open tenant %s: %w", a.Tenant, err)
	}
	if Disabled(tenant.Features.DisabledEvents, a) {
		return nil
	}
	if err := w.deps.Sender.Send(ctx, a); err != nil {
		w.logger.ErrorContext(ctx, "deliver webhook", "tenant", a.Tenant, "event", a.Event,
			"bucket", a.BucketID, "name", a.Name, "attempt", j.Attempt, "error", err)
		return err
	}
	return nil
}

// Disabled reports whether a tenant's disabled events suppress a webhook:
// they name the event type as "Webhook:<type>", or one key's events as
// "Webhook:<type>:<bucket>/<name>".
func Disabled(disabled []string, j core.WebhookJob) bool {
	if len(disabled) == 0 {
		return false
	}
	all := "Webhook:" + string(j.Event)
	return slices.Contains(disabled, all) || slices.Contains(disabled, all+":"+j.BucketID+"/"+j.Name)
}

// objectDeleteWorker deletes the bytes of a version no row references.
type objectDeleteWorker struct {
	river.WorkerDefaults[core.ObjectDeleteJob]
	deps Deps
}

func (w *objectDeleteWorker) NextRetry(j *river.Job[core.ObjectDeleteJob]) time.Time {
	return cleanupBackoff.next(time.Now(), j.Attempt)
}

func (w *objectDeleteWorker) Work(ctx context.Context, j *river.Job[core.ObjectDeleteJob]) error {
	a := j.Args
	_, store, err := w.deps.Tenants.Open(ctx, a.Tenant)
	if err != nil {
		return fmt.Errorf("open tenant %s: %w", a.Tenant, err)
	}
	// A row may have come to reference the version since the job was
	// queued: a restore, or a retried write. Its bytes then stay.
	var referenced bool
	err = store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		o, err := tx.FindObject(ctx, a.BucketID, a.Name, core.FindObjectOptions{Version: a.Version, IncludeDeleteMarkers: true})
		if errors.Is(err, core.ErrNoSuchBucket) {
			return nil
		}
		referenced = o != nil
		return err
	})
	if err != nil {
		return fmt.Errorf("check references: %w", err)
	}
	if referenced {
		return nil
	}
	loc := naming.Location{Tenant: a.Tenant, Bucket: a.BucketID, Key: a.Name, Version: a.Version}
	res, err := w.deps.Backend.Delete(ctx, loc)
	if err != nil {
		return fmt.Errorf("delete %s: %w", loc.BackendKey(), err)
	}
	for _, r := range res {
		if r.Err != nil {
			return fmt.Errorf("delete %s: %w", r.Location.BackendKey(), r.Err)
		}
	}
	return nil
}

// objectBackupWorker copies the bytes of a version no row references to
// their backup location and then, with DeleteOriginal, deletes them.
type objectBackupWorker struct {
	river.WorkerDefaults[core.ObjectBackupJob]
	deps   Deps
	logger *slog.Logger
}

// Timeout lets a copy of a large object run: upstream's 30 minutes.
func (w *objectBackupWorker) Timeout(*river.Job[core.ObjectBackupJob]) time.Duration {
	return 30 * time.Minute
}

func (w *objectBackupWorker) NextRetry(j *river.Job[core.ObjectBackupJob]) time.Time {
	return cleanupBackoff.next(time.Now(), j.Attempt)
}

func (w *objectBackupWorker) Work(ctx context.Context, j *river.Job[core.ObjectBackupJob]) error {
	a := j.Args
	_, store, err := w.deps.Tenants.Open(ctx, a.Tenant)
	if err != nil {
		return fmt.Errorf("open tenant %s: %w", a.Tenant, err)
	}
	// A row may have come to reference the version since the scan: its
	// bytes are no orphan then.
	var referenced bool
	err = store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		o, err := tx.FindObject(ctx, a.BucketID, a.Name, core.FindObjectOptions{Version: a.Version, IncludeDeleteMarkers: true})
		if errors.Is(err, core.ErrNoSuchBucket) {
			return nil
		}
		referenced = o != nil
		return err
	})
	if err != nil {
		return fmt.Errorf("check references: %w", err)
	}
	if referenced {
		return nil
	}
	loc := naming.Location{Tenant: a.Tenant, Bucket: a.BucketID, Key: a.Name, Version: a.Version}
	backup := loc.Backup()
	if _, err := w.deps.Backend.Copy(ctx, loc, backup, core.CopyOptions{}); err != nil {
		if !core.HasCode(err, core.CodeNoSuchKey) || !a.DeleteOriginal {
			return fmt.Errorf("back up %s: %w", loc.BackendKey(), err)
		}
		// An earlier attempt may have deleted the source after copying it.
		if _, err := w.deps.Backend.Head(ctx, backup); err != nil {
			if !core.HasCode(err, core.CodeNoSuchKey) {
				return fmt.Errorf("head %s: %w", backup.BackendKey(), err)
			}
			w.logger.WarnContext(ctx, "orphan backup skipped: source and backup are missing",
				"tenant", a.Tenant, "key", loc.BackendKey())
		}
		return nil
	}
	if !a.DeleteOriginal {
		return nil
	}
	res, err := w.deps.Backend.Delete(ctx, loc)
	if err != nil {
		return fmt.Errorf("delete %s: %w", loc.BackendKey(), err)
	}
	for _, r := range res {
		if r.Err != nil {
			return fmt.Errorf("delete %s: %w", r.Location.BackendKey(), r.Err)
		}
	}
	return nil
}

// deleteAllBeforeWorker empties a bucket of the rows created before a time.
// Each batch deletes the rows and queues their webhooks and byte deletions
// in one transaction. When its budget runs out with rows left, the last
// batch also queues the job again.
type deleteAllBeforeWorker struct {
	river.WorkerDefaults[core.ObjectDeleteAllBeforeJob]
	deps   Deps
	batch  int
	budget time.Duration
}

func (w *deleteAllBeforeWorker) NextRetry(j *river.Job[core.ObjectDeleteAllBeforeJob]) time.Time {
	return defaultBackoff.next(time.Now(), j.Attempt)
}

func (w *deleteAllBeforeWorker) Work(ctx context.Context, j *river.Job[core.ObjectDeleteAllBeforeJob]) error {
	a := j.Args
	_, store, err := w.deps.Tenants.Open(ctx, a.Tenant)
	if err != nil {
		return fmt.Errorf("open tenant %s: %w", a.Tenant, err)
	}
	deadline := time.Now().Add(w.budget)
	for {
		more := false
		err := store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
			rows, err := tx.DeleteObjectsBefore(ctx, a.BucketID, a.Before, w.batch)
			if err != nil {
				return err
			}
			at := time.Now()
			jobs := make([]core.Job, 0, 2*len(rows)+1)
			for _, o := range rows {
				jobs = append(jobs, removedJobs(a.Tenant, a.BucketID, o, at)...)
			}
			more = len(rows) == w.batch
			if more && !time.Now().Before(deadline) {
				jobs = append(jobs, a)
			}
			return tx.Enqueue(ctx, jobs...)
		})
		if err != nil {
			return fmt.Errorf("delete objects of %s before %s: %w", a.BucketID, a.Before.Format(time.RFC3339), err)
		}
		if !more || !time.Now().Before(deadline) {
			return nil
		}
	}
}

// removedJobs reports a hard-deleted row and queues its bytes.
func removedJobs(tenant, bucketID string, o core.Object, at time.Time) []core.Job {
	job := core.WebhookJob{
		Event: core.EventObjectRemoved, Tenant: tenant, BucketID: bucketID,
		Name: o.Name, Version: o.Version, Metadata: o.Metadata, At: at,
	}
	if o.IsDeleteMarker {
		return []core.Job{job}
	}
	job.BytesChanged, job.ObjectsChanged = -o.Size(), -1
	return []core.Job{job, core.ObjectDeleteJob{Tenant: tenant, BucketID: bucketID, Name: o.Name, Version: o.Version}}
}

// purgeWorker purges the CDN cache.
type purgeWorker struct {
	river.WorkerDefaults[core.PurgeCacheJob]
	deps   Deps
	logger *slog.Logger
}

func (w *purgeWorker) NextRetry(j *river.Job[core.PurgeCacheJob]) time.Time {
	return defaultBackoff.next(time.Now(), j.Attempt)
}

func (w *purgeWorker) Timeout(*river.Job[core.PurgeCacheJob]) time.Duration { return 15 * time.Second }

func (w *purgeWorker) Work(ctx context.Context, j *river.Job[core.PurgeCacheJob]) error {
	if w.deps.Purger == nil {
		return nil
	}
	a := j.Args
	if err := w.deps.Purger.Purge(ctx, a.Tenant, a.BucketID, a.Name); err != nil {
		w.logger.ErrorContext(ctx, "purge CDN cache", "tenant", a.Tenant, "bucket", a.BucketID, "name", a.Name, "error", err)
		return err
	}
	return nil
}

// wakeLimit is how many due buckets one wake starts.
const wakeLimit = 100

// inserter inserts follow-up jobs; nil means the River client of the
// work context.
type inserter func(ctx context.Context, params []river.InsertManyParams) error

func (f inserter) insert(ctx context.Context, params ...river.InsertManyParams) error {
	if len(params) == 0 {
		return nil
	}
	if f != nil {
		return f(ctx, params)
	}
	client := river.ClientFromContext[pgx.Tx](ctx)
	if _, err := client.InsertMany(ctx, params); err != nil {
		return fmt.Errorf("insert follow-up jobs: %w", err)
	}
	return nil
}

// planned returns the insert of a lifecycle job planned for at: scheduled
// then, and unique among the jobs not yet finished.
func planned(args river.JobArgs, at time.Time) river.InsertManyParams {
	return river.InsertManyParams{Args: args, InsertOpts: &river.InsertOpts{
		Queue:       QueueLifecycle,
		MaxAttempts: maxAttempts,
		ScheduledAt: at,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
			rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled,
		}},
	}}
}

// lifecycleScan is the periodic job that wakes every tenant's lifecycle
// schedule, in case a wake was lost.
type lifecycleScan struct{}

const jobLifecycleScan = "lifecycle_scan"

func (lifecycleScan) Kind() string { return jobLifecycleScan }

func (lifecycleScan) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueLifecycle, MaxAttempts: 1}
}

// scanWorker wakes every tenant.
type scanWorker struct {
	river.WorkerDefaults[lifecycleScan]
	deps   Deps
	insert inserter
}

func (w *scanWorker) Work(ctx context.Context, _ *river.Job[lifecycleScan]) error {
	if w.deps.Lifecycle == nil {
		return nil
	}
	tenants, err := w.deps.Lifecycle.Tenants(ctx)
	if err != nil {
		return fmt.Errorf("list lifecycle tenants: %w", err)
	}
	at := time.Now().UTC().Truncate(time.Minute)
	params := make([]river.InsertManyParams, len(tenants))
	for i, id := range tenants {
		params[i] = planned(core.LifecycleWakeJob{Tenant: id, At: at}, at)
	}
	return w.insert.insert(ctx, params...)
}

// wakeWorker starts the due bucket runs of a tenant and plans its next
// wake.
type wakeWorker struct {
	river.WorkerDefaults[core.LifecycleWakeJob]
	deps   Deps
	insert inserter
}

func (w *wakeWorker) NextRetry(j *river.Job[core.LifecycleWakeJob]) time.Time {
	return defaultBackoff.next(time.Now(), j.Attempt)
}

func (w *wakeWorker) Work(ctx context.Context, j *river.Job[core.LifecycleWakeJob]) error {
	if w.deps.Lifecycle == nil {
		return nil
	}
	tenant := j.Args.Tenant
	due, next, err := w.deps.Lifecycle.DueBuckets(ctx, tenant, wakeLimit)
	if err != nil {
		return fmt.Errorf("due lifecycle buckets of %s: %w", tenant, err)
	}
	now := time.Now().UTC()
	at := now.Truncate(time.Minute)
	var params []river.InsertManyParams
	for _, b := range due {
		params = append(params, planned(core.LifecycleBucketRunJob{Tenant: tenant, BucketID: b, At: at}, now))
	}
	if len(due) == wakeLimit {
		next = now.Add(time.Second)
	}
	if !next.IsZero() {
		next = next.UTC().Truncate(time.Second)
		params = append(params, planned(core.LifecycleWakeJob{Tenant: tenant, At: next}, next))
	}
	return w.insert.insert(ctx, params...)
}

// bucketRunWorker runs a bucket's lifecycle and plans what follows: the
// rest of a yielded run, or the wake of the bucket's next run.
type bucketRunWorker struct {
	river.WorkerDefaults[core.LifecycleBucketRunJob]
	deps   Deps
	logger *slog.Logger
	insert inserter
}

func (w *bucketRunWorker) NextRetry(j *river.Job[core.LifecycleBucketRunJob]) time.Time {
	return defaultBackoff.next(time.Now(), j.Attempt)
}

func (w *bucketRunWorker) Timeout(*river.Job[core.LifecycleBucketRunJob]) time.Duration {
	return 10 * time.Minute
}

func (w *bucketRunWorker) Work(ctx context.Context, j *river.Job[core.LifecycleBucketRunJob]) error {
	if w.deps.Lifecycle == nil {
		return nil
	}
	a := j.Args
	again, next, err := w.deps.Lifecycle.RunBucket(ctx, a.Tenant, a.BucketID)
	if err != nil {
		w.logger.ErrorContext(ctx, "lifecycle run", "tenant", a.Tenant, "bucket", a.BucketID, "attempt", j.Attempt, "error", err)
		return err
	}
	if next.IsZero() {
		return nil
	}
	next = next.UTC().Truncate(time.Second)
	if again {
		return w.insert.insert(ctx, planned(core.LifecycleBucketRunJob{Tenant: a.Tenant, BucketID: a.BucketID, At: next}, next))
	}
	return w.insert.insert(ctx, planned(core.LifecycleWakeJob{Tenant: a.Tenant, At: next}, next))
}

// migrateWorker migrates a tenant database.
type migrateWorker struct {
	river.WorkerDefaults[core.TenantMigrateJob]
	deps Deps
}

// Timeout lets a long migration run.
func (w *migrateWorker) Timeout(*river.Job[core.TenantMigrateJob]) time.Duration {
	return 30 * time.Minute
}

func (w *migrateWorker) Work(ctx context.Context, j *river.Job[core.TenantMigrateJob]) error {
	if w.deps.Migrator == nil {
		return nil
	}
	if err := w.deps.Migrator.Migrate(ctx, j.Args.Tenant); err != nil {
		return fmt.Errorf("migrate tenant %s: %w", j.Args.Tenant, err)
	}
	return nil
}

// catalogDeleteWorker deletes a deleted analytics bucket's catalog.
type catalogDeleteWorker struct {
	river.WorkerDefaults[core.IcebergCatalogDeleteJob]
	deps Deps
}

func (w *catalogDeleteWorker) NextRetry(j *river.Job[core.IcebergCatalogDeleteJob]) time.Time {
	return cleanupBackoff.next(time.Now(), j.Attempt)
}

func (w *catalogDeleteWorker) Timeout(*river.Job[core.IcebergCatalogDeleteJob]) time.Duration {
	return 10 * time.Minute
}

func (w *catalogDeleteWorker) Work(ctx context.Context, j *river.Job[core.IcebergCatalogDeleteJob]) error {
	if w.deps.Iceberg == nil {
		return nil
	}
	if err := w.deps.Iceberg.DeleteCatalog(ctx, j.Args.Tenant, j.Args.CatalogID); err != nil {
		return fmt.Errorf("delete iceberg catalog %s/%s: %w", j.Args.Tenant, j.Args.CatalogID, err)
	}
	return nil
}

// reclaimWorker works one batch of a shard slot reclaim run and queues the
// next.
type reclaimWorker struct {
	river.WorkerDefaults[core.IcebergReclaimJob]
	deps   Deps
	insert func(ctx context.Context, params []river.InsertManyParams) error
}

func (w *reclaimWorker) NextRetry(j *river.Job[core.IcebergReclaimJob]) time.Time {
	return defaultBackoff.next(time.Now(), j.Attempt)
}

func (w *reclaimWorker) Timeout(*river.Job[core.IcebergReclaimJob]) time.Duration {
	return 10 * time.Minute
}

func (w *reclaimWorker) Work(ctx context.Context, j *river.Job[core.IcebergReclaimJob]) error {
	if w.deps.Iceberg == nil {
		return nil
	}
	next, err := w.deps.Iceberg.Reclaim(ctx, j.Args)
	if err != nil {
		return fmt.Errorf("reclaim iceberg shard slots (run %s): %w", j.Args.RunID, err)
	}
	if next == "" {
		return nil
	}
	cont := j.Args
	cont.After = next
	a, err := argsOf(cont)
	if err != nil {
		return err
	}
	return inserter(w.insert).insert(ctx, river.InsertManyParams{Args: a})
}
