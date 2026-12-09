package lifecycle

import (
	"fmt"
	"iter"
	"time"
)

// Limits of a lifecycle run.
const (
	// MaxPageSize is the most version rows one evaluation page examines.
	MaxPageSize = 480
	// MaxDeleteBatchSize is the most versions deleted in one transaction. It
	// stays below PostgreSQL's 64 cached subtransaction IDs.
	MaxDeleteBatchSize = 48
)

// julianDayZero is the first day PostgreSQL timestamps can hold
// (4714-11-24 BC), in days since the Unix epoch.
const julianDayZero = -2_440_588

const day = 24 * time.Hour

// Cutoff is the exclusive upper bound on the time a version became noncurrent:
// versions archived strictly before it are old enough to expire. The negative
// infinity cutoff matches no version.
type Cutoff struct {
	// Time is the cutoff, at midnight UTC. It is zero for negative infinity.
	Time time.Time
	// NegativeInfinity is set when the cutoff falls before every timestamp
	// PostgreSQL can store.
	NegativeInfinity bool
}

// Compare returns -1, 0 or +1 as c is before, equal to or after o.
func (c Cutoff) Compare(o Cutoff) int {
	switch {
	case c.NegativeInfinity && o.NegativeInfinity:
		return 0
	case c.NegativeInfinity:
		return -1
	case o.NegativeInfinity:
		return 1
	}
	return c.Time.Compare(o.Time)
}

// NoncurrentCutoff returns the cutoff for a rule keeping versions for days
// days. It counts whole UTC days: the snapshot's UTC date minus days, at
// midnight, so every version of one day expires together whatever the time of
// the run.
func NoncurrentCutoff(snapshotAt time.Time, days int64) (Cutoff, error) {
	if days < 1 || days > maxSafeInteger {
		return Cutoff{}, malformed("NoncurrentDays must be between 1 and %d", int64(maxSafeInteger))
	}
	snapshotDay := floorDiv(snapshotAt.UnixMilli(), day.Milliseconds())
	if days > snapshotDay-julianDayZero {
		return Cutoff{NegativeInfinity: true}, nil
	}
	cutoffDay := snapshotDay - days
	if cutoffDay <= julianDayZero {
		return Cutoff{NegativeInfinity: true}, nil
	}
	return Cutoff{Time: time.UnixMilli(cutoffDay * day.Milliseconds()).UTC()}, nil
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// EvaluationRule is an enabled rule compiled against a run's snapshot time. A
// noncurrent version is eligible when it was archived before Cutoff and more
// than NewerNoncurrentVersions newer noncurrent versions of its object exist.
type EvaluationRule struct {
	Cutoff Cutoff
	// NewerNoncurrentVersions is 0 when the rule keeps no versions by count.
	NewerNoncurrentVersions int64
}

// Compile turns the enabled rules of a configuration into evaluation rules,
// dropping rules another rule dominates: since a version expires when any rule
// selects it, a rule whose cutoff is no later and whose kept count is no smaller
// than another's adds nothing. Of equal rules the first is kept.
func Compile(c Configuration, snapshotAt time.Time) ([]EvaluationRule, error) {
	var compiled []EvaluationRule
	for _, r := range c.Rules {
		if r.Status != StatusEnabled {
			continue
		}
		if r.NewerNoncurrentVersions < 0 || r.NewerNoncurrentVersions > MaxNewerNoncurrentVersions {
			return nil, malformed("NewerNoncurrentVersions must be between 1 and %d", MaxNewerNoncurrentVersions)
		}
		cutoff, err := NoncurrentCutoff(snapshotAt, r.NoncurrentDays)
		if err != nil {
			return nil, err
		}
		compiled = append(compiled, EvaluationRule{Cutoff: cutoff, NewerNoncurrentVersions: r.NewerNoncurrentVersions})
	}
	var out []EvaluationRule
	for i, r := range compiled {
		dominated := false
		for j, o := range compiled {
			if i == j {
				continue
			}
			cmp := o.Cutoff.Compare(r.Cutoff)
			if cmp >= 0 && o.NewerNoncurrentVersions <= r.NewerNoncurrentVersions &&
				(cmp > 0 || o.NewerNoncurrentVersions < r.NewerNoncurrentVersions || j < i) {
				dominated = true
				break
			}
		}
		if !dominated {
			out = append(out, r)
		}
	}
	return out, nil
}

// Cursor is a position in a bucket's noncurrent versions, ordered by archive
// time and then name.
type Cursor struct {
	ArchivedAt time.Time
	Name       string
}

// Candidate is a noncurrent version an evaluation page found eligible.
type Candidate struct {
	ID             string
	Name           string
	Version        string
	IsDeleteMarker bool
	ArchivedAt     time.Time
	// RawRowNumber is the candidate's one-based position among all the rows
	// the page examined, eligible or not.
	RawRowNumber int
}

// Page is the result of evaluating one page of noncurrent versions.
type Page struct {
	RawRowsExamined int
	Candidates      []Candidate
	// PageEnd is the last row examined; nil when the page was empty.
	PageEnd *Cursor
	// Exhausted is set when no rows remain after the page.
	Exhausted bool
}

// Batch is a slice of a page deleted in one transaction. A run that stops after
// a batch resumes from PageEnd and sees every remaining candidate exactly once.
type Batch struct {
	Candidates      []Candidate
	RawRowsExamined int
	PageEnd         *Cursor
}

// CheckDeleteBatchSize reports whether size is a valid delete batch size.
func CheckDeleteBatchSize(size int) error {
	if size < 1 || size > MaxDeleteBatchSize {
		return fmt.Errorf("lifecycle delete batch size must be between 1 and %d", MaxDeleteBatchSize)
	}
	return nil
}

// Batches splits a page's candidates into batches of at most size. Each batch
// accounts for the raw rows up to its last candidate, and the final batch for
// the rest of the page, so the batches' row counts add up to the page's. A page
// without candidates yields no batches.
func Batches(p Page, size int) (iter.Seq[Batch], error) {
	if err := CheckDeleteBatchSize(size); err != nil {
		return nil, err
	}
	return func(yield func(Batch) bool) {
		consumed := 0
		for offset := 0; offset < len(p.Candidates); offset += size {
			candidates := p.Candidates[offset:min(offset+size, len(p.Candidates))]
			last := candidates[len(candidates)-1]
			end, pageEnd := last.RawRowNumber, &Cursor{ArchivedAt: last.ArchivedAt, Name: last.Name}
			if offset+size >= len(p.Candidates) {
				end, pageEnd = p.RawRowsExamined, p.PageEnd
			}
			if !yield(Batch{Candidates: candidates, RawRowsExamined: end - consumed, PageEnd: pageEnd}) {
				return
			}
			consumed = end
		}
	}, nil
}
