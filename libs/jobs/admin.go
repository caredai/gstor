package jobs

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// QueueStats are the job counts of a queue.
type QueueStats struct {
	Queue string
	// Available jobs wait to run now; Scheduled ones wait for a later
	// time, Retryable ones for a retry after a failed attempt.
	Available, Scheduled, Running, Retryable int64
	// Discarded jobs are the dead letters: they failed their last attempt.
	Discarded int64
}

// Stats returns the job counts of every queue, in name order.
func (q *Queue) Stats(ctx context.Context) ([]QueueStats, error) {
	rows, err := q.pool.Query(ctx, `
SELECT queue,
       count(*) FILTER (WHERE state = 'available'),
       count(*) FILTER (WHERE state IN ('scheduled', 'pending')),
       count(*) FILTER (WHERE state = 'running'),
       count(*) FILTER (WHERE state = 'retryable'),
       count(*) FILTER (WHERE state = 'discarded')
FROM river_job
WHERE state <> 'completed' AND state <> 'cancelled'
GROUP BY queue`)
	if err != nil {
		return nil, fmt.Errorf("jobs: queue stats: %w", err)
	}
	defer rows.Close()
	byQueue := map[string]QueueStats{}
	for rows.Next() {
		var s QueueStats
		if err := rows.Scan(&s.Queue, &s.Available, &s.Scheduled, &s.Running, &s.Retryable, &s.Discarded); err != nil {
			return nil, fmt.Errorf("jobs: queue stats: %w", err)
		}
		byQueue[s.Queue] = s
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("jobs: queue stats: %w", err)
	}
	for _, name := range Queues {
		if _, ok := byQueue[name]; !ok {
			byQueue[name] = QueueStats{Queue: name}
		}
	}
	out := make([]QueueStats, 0, len(byQueue))
	for _, s := range byQueue {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b QueueStats) int { return strings.Compare(a.Queue, b.Queue) })
	return out, nil
}

// liveStates are the states in which a unique job holds its key.
const liveStates = `('available', 'pending', 'running', 'retryable', 'scheduled')`

// Replay makes up to limit dead letters of queue, oldest first, available
// again with their attempts reset. A dead letter whose unique key a live
// job holds, or that shares its key with an older dead letter replayed
// now, stays discarded: conflicts counts those left in the queue.
func (q *Queue) Replay(ctx context.Context, queue string, limit int) (replayed, conflicts int, err error) {
	tag, err := q.pool.Exec(ctx, `
WITH dead AS (
  SELECT j.id, row_number() OVER (PARTITION BY coalesce(j.unique_key, int8send(j.id)) ORDER BY j.finalized_at, j.id) AS n,
         j.finalized_at
  FROM river_job j
  WHERE j.state = 'discarded' AND j.queue = $1
    AND (j.unique_key IS NULL OR NOT EXISTS (
      SELECT 1 FROM river_job o
      WHERE o.unique_key = j.unique_key AND o.state IN `+liveStates+`))
), picked AS (
  SELECT id FROM dead WHERE n = 1 ORDER BY finalized_at, id LIMIT $2
)
UPDATE river_job j
SET state = 'available', attempt = 0, scheduled_at = now(), finalized_at = NULL
FROM picked
WHERE j.id = picked.id`, queue, limit)
	if err != nil {
		return 0, 0, fmt.Errorf("jobs: replay %s: %w", queue, err)
	}
	err = q.pool.QueryRow(ctx, `
SELECT count(*) FROM river_job j
WHERE j.state = 'discarded' AND j.queue = $1 AND j.unique_key IS NOT NULL AND EXISTS (
  SELECT 1 FROM river_job o
  WHERE o.unique_key = j.unique_key AND o.state IN `+liveStates+`)`, queue).Scan(&conflicts)
	if err != nil {
		return 0, 0, fmt.Errorf("jobs: replay %s: %w", queue, err)
	}
	return int(tag.RowsAffected()), conflicts, nil
}
