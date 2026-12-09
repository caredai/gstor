package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
)

// Lifecycle run defaults.
const (
	// DefaultLifecycleInterval separates a bucket's completed runs.
	DefaultLifecycleInterval = 24 * time.Hour
	// DefaultLifecycleLease is how long a run holds its claim between
	// progress saves.
	DefaultLifecycleLease = 5 * time.Minute
	// DefaultLifecycleBudget is how long one RunLifecycle call works before
	// it yields the bucket to others.
	DefaultLifecycleBudget = time.Minute
	// lifecycleFairnessDelay is how soon a yielded bucket runs again.
	lifecycleFairnessDelay = 5 * time.Second
	// lifecycleRetryBase and lifecycleRetryMax bound the backoff of
	// failed runs.
	lifecycleRetryBase = 5 * time.Minute
	lifecycleRetryMax  = 6 * time.Hour
)

// LifecycleConfig tunes lifecycle runs. Zero fields take the defaults.
type LifecycleConfig struct {
	// Interval separates a bucket's completed runs; DefaultLifecycleInterval
	// by default. Each bucket adds a stable jitter of up to a tenth of it.
	Interval time.Duration
	// Lease is DefaultLifecycleLease by default.
	Lease time.Duration
	// Budget is DefaultLifecycleBudget by default.
	Budget time.Duration
	// PageSize is how many versions one evaluation examines;
	// lifecycle.MaxPageSize by default.
	PageSize int
	// BatchSize is how many versions one transaction deletes;
	// lifecycle.MaxDeleteBatchSize by default.
	BatchSize int
}

func (c LifecycleConfig) withDefaults() LifecycleConfig {
	if c.Interval <= 0 {
		c.Interval = DefaultLifecycleInterval
	}
	if c.Lease <= 0 {
		c.Lease = DefaultLifecycleLease
	}
	if c.Budget <= 0 {
		c.Budget = DefaultLifecycleBudget
	}
	if c.PageSize <= 0 || c.PageSize > lifecycle.MaxPageSize {
		c.PageSize = lifecycle.MaxPageSize
	}
	if c.BatchSize <= 0 || c.BatchSize > lifecycle.MaxDeleteBatchSize {
		c.BatchSize = lifecycle.MaxDeleteBatchSize
	}
	return c
}

// LifecycleOutcome says how a RunLifecycle call ended.
type LifecycleOutcome string

// Lifecycle run outcomes.
const (
	// LifecycleNotDue: the bucket was not due, claimed by another run, or
	// gone.
	LifecycleNotDue LifecycleOutcome = "not_due"
	// LifecycleCompleted: the run finished; the next is due an interval
	// later.
	LifecycleCompleted LifecycleOutcome = "completed"
	// LifecycleYielded: the run used its budget and resumes shortly.
	LifecycleYielded LifecycleOutcome = "yielded"
	// LifecyclePaused: the tenant lacks the lifecycle feature.
	LifecyclePaused LifecycleOutcome = "paused"
	// LifecycleIdle: the bucket has no enabled rules or no versioning and
	// is unscheduled.
	LifecycleIdle LifecycleOutcome = "idle"
	// LifecycleFailed: the run failed and retries with backoff.
	LifecycleFailed LifecycleOutcome = "failed"
	// LifecycleLost: another run took the claim over.
	LifecycleLost LifecycleOutcome = "lost"
)

// LifecycleRun is the outcome of one RunLifecycle call.
type LifecycleRun struct {
	Outcome LifecycleOutcome
	// Claimed is false when the bucket was not due or another run held it.
	Claimed bool
	// Again is set when the run yielded with work left.
	Again bool
	// NextRunAt is when the bucket is due again; zero when it has no
	// schedule.
	NextRunAt time.Time
	// Counters are the totals of the run so far.
	Counters lifecycle.Counters
}

// errClaimLost aborts a run whose claim another run took over.
var errClaimLost = errors.New("lifecycle claim lost")

// DueLifecycleBuckets returns up to limit buckets whose lifecycle run is
// due, and when the next later run falls due: zero when none is scheduled.
func (s *Service) DueLifecycleBuckets(ctx context.Context, limit int) ([]string, time.Time, error) {
	var due []string
	var next time.Time
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		due, next, err = tx.DueLifecycle(ctx, s.now().UTC(), limit)
		return err
	})
	return due, next, err
}

// RunLifecycle expires a bucket's noncurrent versions by its lifecycle
// rules, if its run is due. It works for at most the configured budget,
// saving progress after every page and delete batch, so that a crashed or
// yielded run resumes where it stopped. A run applies the rules as of its
// snapshot time, and starts over when the rules change. Deleted versions'
// bytes are removed by object_delete jobs queued with the rows' deletion.
//
// A failed run is recorded on the bucket and retried with backoff; the
// error is logged, not returned. Errors are returned only when the state
// itself cannot be saved.
func (s *Service) RunLifecycle(ctx context.Context, bucketID string, cfg LifecycleConfig) (LifecycleRun, error) {
	cfg = cfg.withDefaults()
	start := s.now().UTC()
	claimID := core.NewUUID()
	var st *core.LifecycleState
	var l core.BucketLifecycle
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		st, err = tx.ClaimLifecycle(ctx, bucketID, claimID, start, start.Add(cfg.Lease))
		if err != nil || st == nil {
			return err
		}
		l, err = tx.FindLifecycle(ctx, bucketID)
		return err
	})
	switch {
	case errors.Is(err, core.ErrNoSuchBucket):
		return LifecycleRun{Outcome: LifecycleNotDue}, nil
	case err != nil:
		return LifecycleRun{Outcome: LifecycleFailed}, fmt.Errorf("claim lifecycle of %s: %w", bucketID, err)
	case st == nil:
		return LifecycleRun{Outcome: LifecycleNotDue}, nil
	}
	r := &lifecycleRunner{s: s, cfg: cfg, bucketID: bucketID, claimID: claimID, failures: st.FailureCount}

	if !s.tenant.Features.LifecycleAPIAvailable {
		// Paused: keep the progress and look again after an interval.
		return r.release(ctx, LifecyclePaused, st.Continuation, start.Add(cfg.Interval))
	}
	if l.Configuration == nil || l.Generation == "" || l.Versioning == core.VersioningDisabled {
		return r.release(ctx, LifecycleIdle, nil, time.Time{})
	}
	cont, err := lifecycle.DecodeContinuation(st.Continuation)
	if st.Continuation == nil || err != nil || cont.Generation != l.Generation {
		if err != nil && st.Continuation != nil {
			s.cfg.Logger.WarnContext(ctx, "lifecycle continuation discarded",
				slog.String("tenant", s.tenant.ID), slog.String("bucket", bucketID), slog.Any("error", err))
		}
		cont, err = lifecycle.NewContinuation(core.NewUUID(), l.Generation, start)
		if err != nil {
			return r.fail(ctx, st.Continuation, err)
		}
	}
	rules, err := lifecycle.Compile(*l.Configuration, cont.SnapshotAt)
	if err != nil {
		return r.fail(ctx, st.Continuation, err)
	}
	if len(rules) == 0 {
		return r.release(ctx, LifecycleIdle, nil, time.Time{})
	}

	saved := st.Continuation
	for {
		page, err := r.evaluate(ctx, cont, rules)
		if err != nil {
			return r.fail(ctx, saved, err)
		}
		if len(page.Candidates) == 0 {
			if cont, err = cont.AdvanceEmptyPage(page); err != nil {
				return r.fail(ctx, saved, err)
			}
			if saved, err = r.save(ctx, cont); err != nil {
				return r.abort(ctx, saved, err)
			}
		} else {
			batches, err := lifecycle.Batches(page, cfg.BatchSize)
			if err != nil {
				return r.fail(ctx, saved, err)
			}
			for b := range batches {
				var next lifecycle.Continuation
				var data []byte
				err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
					d, err := r.deleteBatch(ctx, tx, b)
					if err != nil {
						return err
					}
					next = cont.AdvanceBatch(b, d)
					data, err = r.update(ctx, tx, next)
					return err
				})
				if err != nil {
					return r.abort(ctx, saved, err)
				}
				cont, saved = next, data
			}
		}
		if page.Exhausted {
			return r.complete(ctx, cont)
		}
		if s.now().Sub(start) >= cfg.Budget {
			out, err := r.release(ctx, LifecycleYielded, saved, s.now().UTC().Add(lifecycleFairnessDelay))
			out.Counters = cont.Counters
			return out, err
		}
	}
}

type lifecycleRunner struct {
	s        *Service
	cfg      LifecycleConfig
	bucketID string
	claimID  string
	failures int
}

func (r *lifecycleRunner) evaluate(ctx context.Context, cont lifecycle.Continuation, rules []lifecycle.EvaluationRule) (lifecycle.Page, error) {
	var page lifecycle.Page
	err := r.s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		page, err = tx.EvaluateLifecycle(ctx, r.bucketID, core.LifecycleQuery{
			SnapshotAt: cont.SnapshotAt, After: cont.Cursor, Rules: rules, PageSize: r.cfg.PageSize,
		})
		return err
	})
	return page, err
}

// deleteBatch deletes a batch's versions and queues the deletion of their
// bytes.
func (r *lifecycleRunner) deleteBatch(ctx context.Context, tx core.Tx, b lifecycle.Batch) (lifecycle.Deleted, error) {
	ids := make([]string, len(b.Candidates))
	for i, c := range b.Candidates {
		ids[i] = c.ID
	}
	rows, err := tx.DeleteNoncurrent(ctx, r.bucketID, ids)
	if err != nil {
		return lifecycle.Deleted{}, err
	}
	var d lifecycle.Deleted
	var jobs []core.Job
	for _, o := range rows {
		if !d.Add(o.IsDeleteMarker, o.Size()) {
			r.s.cfg.Logger.WarnContext(ctx, "lifecycle deleted version size not counted",
				slog.String("tenant", r.s.tenant.ID), slog.String("bucket", r.bucketID),
				slog.String("name", o.Name), slog.String("version", o.Version))
		}
		if !o.IsDeleteMarker {
			jobs = append(jobs, r.s.deleteJob(r.bucketID, o.Name, o.Version))
		}
	}
	return d, tx.Enqueue(ctx, jobs...)
}

// update saves a run's progress in tx and extends its claim.
func (r *lifecycleRunner) update(ctx context.Context, tx core.Tx, cont lifecycle.Continuation) ([]byte, error) {
	data, err := json.Marshal(cont)
	if err != nil {
		return nil, fmt.Errorf("encode lifecycle continuation: %w", err)
	}
	now := r.s.now().UTC()
	until := now.Add(r.cfg.Lease)
	ok, err := tx.UpdateLifecycle(ctx, r.bucketID, r.claimID, core.LifecycleUpdate{
		Continuation: data, ClaimUntil: &until, NextRunAt: &now,
	})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errClaimLost
	}
	return data, nil
}

func (r *lifecycleRunner) save(ctx context.Context, cont lifecycle.Continuation) ([]byte, error) {
	var data []byte
	err := r.s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		data, err = r.update(ctx, tx, cont)
		return err
	})
	return data, err
}

// finish writes the final state of a run, releasing its claim.
func (r *lifecycleRunner) finish(ctx context.Context, u core.LifecycleUpdate) error {
	return r.s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		ok, err := tx.UpdateLifecycle(ctx, r.bucketID, r.claimID, u)
		if err == nil && !ok {
			err = errClaimLost
		}
		return err
	})
}

// result is the outcome of a run that wrote its final state with err.
func (r *lifecycleRunner) result(outcome LifecycleOutcome, err error) (LifecycleRun, error) {
	if errors.Is(err, errClaimLost) || errors.Is(err, core.ErrNoSuchBucket) {
		return LifecycleRun{Outcome: LifecycleLost, Claimed: true}, nil
	}
	if err != nil {
		return LifecycleRun{Outcome: LifecycleFailed, Claimed: true}, fmt.Errorf("save lifecycle state of %s: %w", r.bucketID, err)
	}
	return LifecycleRun{Outcome: outcome, Claimed: true}, nil
}

// release gives up the claim, keeping continuation and scheduling the next
// run at next; a zero next leaves the bucket unscheduled.
func (r *lifecycleRunner) release(ctx context.Context, outcome LifecycleOutcome, continuation []byte, next time.Time) (LifecycleRun, error) {
	u := core.LifecycleUpdate{Continuation: continuation}
	if !next.IsZero() {
		u.NextRunAt = &next
	}
	out, err := r.result(outcome, r.finish(ctx, u))
	out.Again, out.NextRunAt = out.Outcome == LifecycleYielded, next
	return out, err
}

func (r *lifecycleRunner) complete(ctx context.Context, cont lifecycle.Continuation) (LifecycleRun, error) {
	result, err := json.Marshal(cont.Counters)
	if err != nil {
		return LifecycleRun{Outcome: LifecycleFailed, Claimed: true}, fmt.Errorf("encode lifecycle result: %w", err)
	}
	now := r.s.now().UTC()
	next := now.Add(r.cfg.Interval + r.jitter())
	out, err := r.result(LifecycleCompleted, r.finish(ctx, core.LifecycleUpdate{
		NextRunAt: &next, CompletedAt: &now, Result: result,
	}))
	out.NextRunAt, out.Counters = next, cont.Counters
	r.s.cfg.Logger.InfoContext(ctx, "lifecycle run completed",
		slog.String("tenant", r.s.tenant.ID), slog.String("bucket", r.bucketID),
		slog.Int64("versions_examined", cont.Counters.VersionsExamined),
		slog.Int64("object_versions_deleted", cont.Counters.ObjectVersionsDeleted),
		slog.Int64("delete_markers_deleted", cont.Counters.DeleteMarkersDeleted))
	return out, err
}

// jitter spreads buckets' runs over a tenth of the interval, stably per
// bucket.
func (r *lifecycleRunner) jitter() time.Duration {
	h := fnv.New64a()
	_, _ = h.Write([]byte(r.s.tenant.ID + "/" + r.bucketID))
	span := uint64(r.cfg.Interval / 10)
	if span == 0 {
		return 0
	}
	return time.Duration(h.Sum64() % span)
}

// abort ends a run whose work failed after progress was saved: a lost
// claim ends it quietly, anything else is a failure.
func (r *lifecycleRunner) abort(ctx context.Context, saved []byte, err error) (LifecycleRun, error) {
	if errors.Is(err, errClaimLost) || errors.Is(err, core.ErrNoSuchBucket) {
		return LifecycleRun{Outcome: LifecycleLost, Claimed: true}, nil
	}
	return r.fail(ctx, saved, err)
}

// fail records a failed run and schedules a retry with backoff.
func (r *lifecycleRunner) fail(ctx context.Context, saved []byte, cause error) (LifecycleRun, error) {
	if ctx.Err() != nil {
		// Shutting down: the claim expires and another run resumes.
		return LifecycleRun{Outcome: LifecycleFailed, Claimed: true}, fmt.Errorf("lifecycle run of %s: %w", r.bucketID, cause)
	}
	r.s.cfg.Logger.ErrorContext(ctx, "lifecycle run failed",
		slog.String("tenant", r.s.tenant.ID), slog.String("bucket", r.bucketID), slog.Any("error", cause))
	delay := lifecycleRetryMax
	if r.failures < 7 {
		delay = min(lifecycleRetryBase<<r.failures, lifecycleRetryMax)
	}
	next := r.s.now().UTC().Add(delay)
	out, err := r.result(LifecycleFailed, r.finish(ctx, core.LifecycleUpdate{Continuation: saved, NextRunAt: &next, Error: cause.Error()}))
	out.NextRunAt = next
	return out, err
}
