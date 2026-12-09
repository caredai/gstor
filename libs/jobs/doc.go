// Package jobs runs gstor's background jobs on River.
//
// Jobs that follow a metadata change are written to the tenant's
// transactional outbox in the same transaction as the change
// (core.Tx.Enqueue). A Relay moves outbox entries into River, which lives
// in the control database, and Queue runs the workers:
//
//   - webhook delivers object events through a Sender, unless the tenant
//     disabled the event;
//   - object_delete deletes the backend bytes of a version once no row
//     references it;
//   - object_delete_all_before empties a bucket of the rows created before a
//     time, a bounded batch per run, queueing the next run in the same
//     transaction as the last batch;
//   - purge_cdn_cache calls a Purger;
//   - lifecycle_tenant_wake starts the tenant's due lifecycle_bucket_run
//     jobs and schedules the wake of its next due bucket;
//   - lifecycle_bucket_run runs a bucket's lifecycle for a while and
//     schedules the rest of the run, or the wake of its next run;
//   - lifecycle_scan, a periodic job, wakes every tenant, so that a lost
//     wake delays a run by one scan interval at most.
//
// Delivery is at least once: an entry the relay inserted into River stays
// in the outbox when the tenant transaction fails, and River retries a job
// whose attempt failed. Every worker is therefore idempotent.
package jobs
