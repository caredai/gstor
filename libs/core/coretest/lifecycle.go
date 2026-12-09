package coretest

import (
	"cmp"
	"context"
	gomaps "maps"
	"slices"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
)

// LifecycleState is the lifecycle execution state of a bucket, as
// storage.bucket_lifecycle_states holds it.
type LifecycleState struct {
	NextRunAt       *time.Time
	ClaimID         string
	ClaimUntil      *time.Time
	Continuation    []byte
	LastCompletedAt *time.Time
	LastResult      []byte
	FailureCount    int
	LastError       string
}

// Lifecycle returns a bucket's lifecycle state and whether it has one.
func (s *Store) Lifecycle(bucketID string) (LifecycleState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.st.states[bucketID]
	return st, ok
}

// wakeLifecycle makes a bucket with rules and versioning due now, as the
// wake_lifecycle_state trigger does. Due now is the zero time here, so
// that any clock finds it due.
func (t *tx) wakeLifecycle(bucketID string) {
	b := t.state().buckets[bucketID]
	l, ok := t.state().lifecycles[bucketID]
	if !ok || l.Configuration == nil || b.Versioning == core.VersioningDisabled {
		return
	}
	st := t.state().states[bucketID]
	st.NextRunAt = &time.Time{}
	t.state().states[bucketID] = st
}

func due(st LifecycleState, now time.Time) bool {
	return st.NextRunAt != nil && !st.NextRunAt.After(now) && (st.ClaimUntil == nil || !st.ClaimUntil.After(now))
}

// ClaimLifecycle implements core.Tx.
func (t *tx) ClaimLifecycle(_ context.Context, bucketID, claimID string, now, until time.Time) (*core.LifecycleState, error) {
	st, ok := t.state().states[bucketID]
	if !ok || !due(st, now) {
		return nil, nil
	}
	st.ClaimID, st.ClaimUntil = claimID, &until
	t.state().states[bucketID] = st
	return &core.LifecycleState{BucketID: bucketID, Continuation: st.Continuation, FailureCount: st.FailureCount}, nil
}

// UpdateLifecycle implements core.Tx.
func (t *tx) UpdateLifecycle(_ context.Context, bucketID, claimID string, u core.LifecycleUpdate) (bool, error) {
	st, ok := t.state().states[bucketID]
	if !ok || st.ClaimID != claimID {
		return false, nil
	}
	st.Continuation, st.ClaimUntil, st.NextRunAt = u.Continuation, u.ClaimUntil, u.NextRunAt
	if u.ClaimUntil == nil {
		st.ClaimID = ""
	}
	switch {
	case u.Error != "":
		st.FailureCount++
		st.LastError = u.Error
	case u.CompletedAt != nil:
		st.LastCompletedAt, st.LastResult = u.CompletedAt, u.Result
		st.FailureCount, st.LastError = 0, ""
	}
	t.state().states[bucketID] = st
	return true, nil
}

// EvaluateLifecycle implements core.Tx.
func (t *tx) EvaluateLifecycle(_ context.Context, bucketID string, q core.LifecycleQuery) (lifecycle.Page, error) {
	var rules []lifecycle.EvaluationRule
	var latest time.Time
	for _, r := range q.Rules {
		if !r.Cutoff.NegativeInfinity {
			rules = append(rules, r)
			if r.Cutoff.Time.After(latest) {
				latest = r.Cutoff.Time
			}
		}
	}
	if len(rules) == 0 || q.PageSize < 1 {
		return lifecycle.Page{Exhausted: true}, nil
	}
	var noncurrent []core.Object
	for _, o := range t.state().objects {
		if o.BucketID == bucketID && o.ArchivedAt != nil && o.Name != "" && !o.ArchivedAt.After(q.SnapshotAt) {
			noncurrent = append(noncurrent, o)
		}
	}
	order := func(a, b core.Object) int {
		return cmp.Or(a.ArchivedAt.Compare(*b.ArchivedAt), cmp.Compare(a.Name, b.Name))
	}
	slices.SortFunc(noncurrent, order)
	var page []core.Object
	for _, o := range noncurrent {
		if !o.ArchivedAt.Before(latest) {
			continue
		}
		if q.After != nil && cmp.Or(o.ArchivedAt.Compare(q.After.ArchivedAt), cmp.Compare(o.Name, q.After.Name)) <= 0 {
			continue
		}
		page = append(page, o)
		if len(page) == q.PageSize {
			break
		}
	}
	p := lifecycle.Page{RawRowsExamined: len(page), Exhausted: len(page) < q.PageSize}
	for i, o := range page {
		newer := int64(0)
		for _, n := range noncurrent {
			if n.Name == o.Name && n.ArchivedAt.After(*o.ArchivedAt) {
				newer++
			}
		}
		eligible := slices.ContainsFunc(rules, func(r lifecycle.EvaluationRule) bool {
			return o.ArchivedAt.Before(r.Cutoff.Time) && (r.NewerNoncurrentVersions == 0 || newer >= r.NewerNoncurrentVersions)
		})
		if eligible && o.Version != "" {
			p.Candidates = append(p.Candidates, lifecycle.Candidate{
				ID: o.ID, Name: o.Name, Version: o.Version, IsDeleteMarker: o.IsDeleteMarker,
				ArchivedAt: *o.ArchivedAt, RawRowNumber: i + 1,
			})
		}
	}
	if n := len(page); n > 0 {
		p.PageEnd = &lifecycle.Cursor{ArchivedAt: *page[n-1].ArchivedAt, Name: page[n-1].Name}
	}
	return p, nil
}

// DeleteNoncurrent implements core.Tx.
func (t *tx) DeleteNoncurrent(_ context.Context, bucketID string, ids []string) ([]core.Object, error) {
	var out []core.Object
	t.state().objects = slices.DeleteFunc(t.state().objects, func(o core.Object) bool {
		if o.BucketID == bucketID && o.ArchivedAt != nil && slices.Contains(ids, o.ID) {
			out = append(out, o)
			return true
		}
		return false
	})
	return out, nil
}

// DueLifecycle implements core.Tx.
func (t *tx) DueLifecycle(_ context.Context, now time.Time, limit int) ([]string, time.Time, error) {
	var due []string
	var next time.Time
	for _, id := range slices.Sorted(gomaps.Keys(t.state().states)) {
		st := t.state().states[id]
		switch {
		case st.NextRunAt == nil:
		case dueAt(st).After(now):
			if next.IsZero() || dueAt(st).Before(next) {
				next = dueAt(st)
			}
		case len(due) < limit:
			due = append(due, id)
		}
	}
	return due, next, nil
}

func dueAt(st LifecycleState) time.Time {
	at := *st.NextRunAt
	if st.ClaimUntil != nil && st.ClaimUntil.After(at) {
		at = *st.ClaimUntil
	}
	return at
}
