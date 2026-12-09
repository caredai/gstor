package store

import (
	"context"
	"fmt"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
)

type lifecycleStateRow struct {
	BucketID     string `db:"bucket_id"`
	Continuation []byte `db:"continuation"`
	FailureCount int    `db:"failure_count"`
}

// ClaimLifecycle implements core.Tx.
func (v *view) ClaimLifecycle(ctx context.Context, bucketID, claimID string, now, until time.Time) (*core.LifecycleState, error) {
	r, err := one[lifecycleStateRow](ctx, v, `UPDATE storage.bucket_lifecycle_states
		SET claim_id = $2, claim_until = $4, last_started_at = $3, updated_at = $3
		WHERE bucket_id = $1 AND next_run_at <= $3 AND (claim_until IS NULL OR claim_until <= $3)
		RETURNING bucket_id, continuation, failure_count`, bucketID, claimID, now, until)
	if err != nil || r == nil {
		return nil, mapError(err)
	}
	return &core.LifecycleState{BucketID: r.BucketID, Continuation: r.Continuation, FailureCount: r.FailureCount}, nil
}

// UpdateLifecycle implements core.Tx.
func (v *view) UpdateLifecycle(ctx context.Context, bucketID, claimID string, u core.LifecycleUpdate) (bool, error) {
	var claim *string
	if u.ClaimUntil != nil {
		claim = &claimID
	}
	var failure *string
	if u.Error != "" {
		failure = &u.Error
	}
	tag, err := v.exec(ctx, `UPDATE storage.bucket_lifecycle_states SET
			continuation = $3, claim_id = $4, claim_until = $5, next_run_at = $6,
			last_completed_at = coalesce($7, last_completed_at),
			last_result = CASE WHEN $7::timestamptz IS NULL THEN last_result ELSE $8::jsonb END,
			failure_count = CASE WHEN $9::text IS NOT NULL THEN failure_count + 1
				WHEN $7::timestamptz IS NOT NULL THEN 0 ELSE failure_count END,
			last_error = CASE WHEN $9::text IS NOT NULL THEN $9
				WHEN $7::timestamptz IS NOT NULL THEN NULL ELSE last_error END,
			updated_at = clock_timestamp()
		WHERE bucket_id = $1 AND claim_id = $2`,
		bucketID, claimID, nullJSON(u.Continuation), claim, u.ClaimUntil, u.NextRunAt,
		u.CompletedAt, nullJSON(u.Result), failure)
	if err != nil {
		return false, mapError(err)
	}
	return tag.RowsAffected() == 1, nil
}

func nullJSON(b []byte) any {
	if b == nil {
		return nil
	}
	return string(b)
}

type evaluatedRow struct {
	ID             string    `db:"id"`
	Name           string    `db:"name"`
	Version        string    `db:"version"`
	IsDeleteMarker bool      `db:"is_delete_marker"`
	ArchivedAt     time.Time `db:"archived_at"`
	RawRowNumber   int       `db:"raw_row_number"`
	Eligible       bool      `db:"eligible"`
}

// EvaluateLifecycle implements core.Tx. A version is eligible when a rule's
// cutoff is after its archive time and, if the rule keeps versions by
// count, at least that many noncurrent versions of its key are newer.
func (v *view) EvaluateLifecycle(ctx context.Context, bucketID string, q core.LifecycleQuery) (lifecycle.Page, error) {
	var cutoffs []time.Time
	var newer []int64
	var latest time.Time
	var probe int64
	for _, r := range q.Rules {
		if r.Cutoff.NegativeInfinity {
			continue
		}
		cutoffs = append(cutoffs, r.Cutoff.Time)
		newer = append(newer, r.NewerNoncurrentVersions)
		if r.Cutoff.Time.After(latest) {
			latest = r.Cutoff.Time
		}
		probe = max(probe, r.NewerNoncurrentVersions)
	}
	if len(cutoffs) == 0 || q.PageSize < 1 {
		return lifecycle.Page{Exhausted: true}, nil
	}
	var afterAt *time.Time
	var afterName *string
	if q.After != nil {
		afterAt, afterName = &q.After.ArchivedAt, &q.After.Name
	}
	rows, err := collect[evaluatedRow](ctx, v, `WITH rules(cutoff_at, newer_noncurrent) AS MATERIALIZED (
			SELECT * FROM unnest($2::timestamptz[], $3::bigint[])
		),
		raw_page AS MATERIALIZED (
			SELECT o.id, o.name, o.version, o.is_delete_marker, o.archived_at
			FROM storage.objects o
			WHERE o.bucket_id = $1 AND o.archived_at IS NOT NULL AND o.name <> ''
				AND o.archived_at <= $4 AND o.archived_at < $5
				AND ($6::timestamptz IS NULL OR (o.archived_at, o.name) > ($6, $7::text COLLATE "C"))
			ORDER BY o.archived_at, o.name
			LIMIT $8
		),
		evaluated AS MATERIALIZED (
			SELECT p.*, coalesce(n.newer_count, 0) AS newer_count,
				row_number() OVER (ORDER BY p.archived_at, p.name)::integer AS raw_row_number
			FROM raw_page p
			LEFT JOIN LATERAL (
				SELECT count(*) AS newer_count FROM (
					SELECT 1 FROM storage.objects n
					WHERE n.bucket_id = $1 AND n.name = p.name AND n.archived_at IS NOT NULL
						AND n.archived_at <= $4 AND n.archived_at > p.archived_at
					ORDER BY n.archived_at
					LIMIT $9
				) bounded
				WHERE EXISTS (SELECT 1 FROM rules WHERE rules.newer_noncurrent > 0 AND p.archived_at < rules.cutoff_at)
			) n ON true
		)
		SELECT e.id::text AS id, e.name, e.version, e.is_delete_marker, e.archived_at, e.raw_row_number,
			e.version <> '' AND EXISTS (
				SELECT 1 FROM rules
				WHERE e.archived_at < rules.cutoff_at
					AND (rules.newer_noncurrent = 0 OR e.newer_count >= rules.newer_noncurrent)
			) AS eligible
		FROM evaluated e
		ORDER BY e.raw_row_number`,
		bucketID, cutoffs, newer, q.SnapshotAt, latest, afterAt, afterName, q.PageSize, probe)
	if err != nil {
		return lifecycle.Page{}, mapError(err)
	}
	p := lifecycle.Page{RawRowsExamined: len(rows), Exhausted: len(rows) < q.PageSize}
	for _, r := range rows {
		if r.Eligible {
			p.Candidates = append(p.Candidates, lifecycle.Candidate{
				ID: r.ID, Name: r.Name, Version: r.Version, IsDeleteMarker: r.IsDeleteMarker,
				ArchivedAt: r.ArchivedAt.UTC(), RawRowNumber: r.RawRowNumber,
			})
		}
	}
	if n := len(rows); n > 0 {
		p.PageEnd = &lifecycle.Cursor{ArchivedAt: rows[n-1].ArchivedAt.UTC(), Name: rows[n-1].Name}
	}
	return p, nil
}

// DeleteNoncurrent implements core.Tx.
func (v *view) DeleteNoncurrent(ctx context.Context, bucketID string, ids []string) ([]core.Object, error) {
	rows, err := collect[objectRow](ctx, v, `DELETE FROM storage.objects
		WHERE bucket_id = $1 AND id = ANY($2::uuid[]) AND archived_at IS NOT NULL
		RETURNING `+objectColumns, bucketID, ids)
	if err != nil {
		return nil, mapError(err)
	}
	return objects(rows)
}

// DueLifecycle implements core.Tx.
func (v *view) DueLifecycle(ctx context.Context, now time.Time, limit int) ([]string, time.Time, error) {
	rows, err := collect[struct {
		BucketID string `db:"bucket_id"`
	}](ctx, v, `SELECT bucket_id FROM storage.bucket_lifecycle_states
		WHERE next_run_at <= $1 AND (claim_until IS NULL OR claim_until <= $1)
		ORDER BY next_run_at, bucket_id LIMIT $2`, now, limit)
	if err != nil {
		return nil, time.Time{}, mapError(err)
	}
	due := make([]string, len(rows))
	for i, r := range rows {
		due[i] = r.BucketID
	}
	next, err := one[struct {
		At *time.Time `db:"at"`
	}](ctx, v, `SELECT min(greatest(next_run_at, claim_until)) AS at FROM storage.bucket_lifecycle_states
		WHERE next_run_at IS NOT NULL AND greatest(next_run_at, claim_until) > $1`, now)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("next lifecycle run: %w", mapError(err))
	}
	var at time.Time
	if next != nil && next.At != nil {
		at = next.At.UTC()
	}
	return due, at, nil
}
