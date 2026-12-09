package core

import (
	"time"

	"github.com/caredai/gstor/libs/lifecycle"
)

// LifecycleState is the claimed lifecycle state of a bucket.
type LifecycleState struct {
	BucketID string
	// Continuation is the stored progress of the current run, as encoded
	// by lifecycle.Continuation; nil when no run is under way.
	Continuation []byte
	// FailureCount counts the runs that failed in a row.
	FailureCount int
}

// LifecycleUpdate changes a claimed lifecycle state.
type LifecycleUpdate struct {
	// Continuation replaces the stored progress; nil clears it.
	Continuation []byte
	// ClaimUntil extends the claim; nil releases it.
	ClaimUntil *time.Time
	// NextRunAt schedules the next run; nil leaves the bucket unscheduled.
	NextRunAt *time.Time
	// CompletedAt marks a finished run with its Result, a JSON object, and
	// resets the failure count.
	CompletedAt *time.Time
	Result      []byte
	// Error records a failed run and counts it.
	Error string
}

// LifecycleQuery selects one evaluation page.
type LifecycleQuery struct {
	// SnapshotAt bounds the run: versions archived after it are left for
	// the next run.
	SnapshotAt time.Time
	// After is the last row of the previous page; nil starts at the oldest.
	After *lifecycle.Cursor
	// Rules are the compiled rules; a version expires when any selects it.
	Rules []lifecycle.EvaluationRule
	// PageSize is how many rows to examine.
	PageSize int
}
