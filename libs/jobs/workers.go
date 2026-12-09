package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/riverqueue/river"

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

// wakeWorker wakes the lifecycle scheduler of a tenant.
type wakeWorker struct {
	river.WorkerDefaults[core.LifecycleWakeJob]
	deps   Deps
	logger *slog.Logger
}

func (w *wakeWorker) NextRetry(j *river.Job[core.LifecycleWakeJob]) time.Time {
	return defaultBackoff.next(time.Now(), j.Attempt)
}

func (w *wakeWorker) Work(ctx context.Context, j *river.Job[core.LifecycleWakeJob]) error {
	if w.deps.Waker == nil {
		return nil
	}
	return w.deps.Waker.Wake(ctx, j.Args.Tenant)
}
