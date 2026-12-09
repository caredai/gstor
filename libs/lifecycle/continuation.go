package lifecycle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// ContinuationVersion is the version of the continuation encoding.
const ContinuationVersion = 1

// ErrInvalidContinuation is returned, wrapped, when a stored continuation
// cannot be decoded. A run whose continuation is invalid starts over.
var ErrInvalidContinuation = errors.New("invalid lifecycle continuation")

// Counters are the running totals of a lifecycle run.
type Counters struct {
	VersionsExamined      int64 `json:"versions_examined"`
	VersionsEligible      int64 `json:"versions_eligible"`
	ObjectVersionsDeleted int64 `json:"object_versions_deleted"`
	DeleteMarkersDeleted  int64 `json:"delete_markers_deleted"`
	BytesDeleted          int64 `json:"bytes_deleted"`
	BatchesCompleted      int64 `json:"batches_completed"`
}

// Deleted counts what one delete batch removed.
type Deleted struct {
	ObjectVersions int64
	DeleteMarkers  int64
	Bytes          int64
}

// Add counts one deleted row. size is the object version's size, ignored for
// delete markers. It reports false, and counts no bytes, when size is negative
// or would overflow the total; the caller should log the row.
func (d *Deleted) Add(isDeleteMarker bool, size int64) bool {
	if isDeleteMarker {
		d.DeleteMarkers++
		return true
	}
	d.ObjectVersions++
	if size < 0 || d.Bytes > math.MaxInt64-size {
		return false
	}
	d.Bytes += size
	return true
}

// Continuation is the persisted progress of a lifecycle run over one bucket:
// the run's snapshot, how far it got and what it did. A run resumes from it
// after a crash or a lease handover.
type Continuation struct {
	Version    int       `json:"continuation_version"`
	RunID      string    `json:"run_id"`
	Generation string    `json:"generation"`
	SnapshotAt time.Time `json:"snapshot_at"`
	Cursor     *Cursor   `json:"cursor,omitempty"`
	Counters   Counters  `json:"counters"`
}

// MarshalJSON encodes a cursor with snake_case keys.
func (c Cursor) MarshalJSON() ([]byte, error) {
	return json.Marshal(cursorJSON(c))
}

// UnmarshalJSON decodes a cursor, rejecting unknown and missing fields.
func (c *Cursor) UnmarshalJSON(data []byte) error {
	var v cursorJSON
	if err := strictUnmarshal(data, &v); err != nil {
		return err
	}
	if v.ArchivedAt.IsZero() || v.Name == "" {
		return errors.New("cursor needs archived_at and name")
	}
	*c = Cursor(v)
	return nil
}

type cursorJSON struct {
	ArchivedAt time.Time `json:"archived_at"`
	Name       string    `json:"name"`
}

// NewContinuation starts a run. runID and generation are UUIDs: the run's own
// ID and the generation of the configuration it applies.
func NewContinuation(runID, generation string, snapshotAt time.Time) (Continuation, error) {
	c := Continuation{Version: ContinuationVersion, RunID: runID, Generation: generation, SnapshotAt: snapshotAt.UTC()}
	if err := c.validate(); err != nil {
		return Continuation{}, err
	}
	return c, nil
}

// AdvanceEmptyPage moves past a page with no eligible versions.
func (c Continuation) AdvanceEmptyPage(p Page) (Continuation, error) {
	if len(p.Candidates) != 0 {
		return Continuation{}, errors.New("lifecycle pages with eligible candidates must be deleted in batches before advancing")
	}
	if p.PageEnd != nil {
		c.Cursor = p.PageEnd
	}
	c.Counters.VersionsExamined += int64(p.RawRowsExamined)
	return c, nil
}

// AdvanceBatch moves past a batch whose deletion committed.
func (c Continuation) AdvanceBatch(b Batch, d Deleted) Continuation {
	c.Cursor = b.PageEnd
	c.Counters.ObjectVersionsDeleted += d.ObjectVersions
	c.Counters.DeleteMarkersDeleted += d.DeleteMarkers
	if c.Counters.BytesDeleted > math.MaxInt64-d.Bytes {
		c.Counters.BytesDeleted = math.MaxInt64
	} else {
		c.Counters.BytesDeleted += d.Bytes
	}
	c.Counters.VersionsExamined += int64(b.RawRowsExamined)
	c.Counters.VersionsEligible += int64(len(b.Candidates))
	if d.ObjectVersions+d.DeleteMarkers > 0 {
		c.Counters.BatchesCompleted++
	}
	return c
}

// DecodeContinuation decodes and validates a stored continuation. Errors wrap
// ErrInvalidContinuation.
func DecodeContinuation(data []byte) (Continuation, error) {
	var c Continuation
	if err := strictUnmarshal(data, &c); err != nil {
		return Continuation{}, fmt.Errorf("%w: %w", ErrInvalidContinuation, err)
	}
	if err := c.validate(); err != nil {
		return Continuation{}, err
	}
	return c, nil
}

func (c Continuation) validate() error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidContinuation, fmt.Sprintf(format, args...))
	}
	switch {
	case c.Version != ContinuationVersion:
		return fail("unsupported version %d", c.Version)
	case !isUUID(c.RunID):
		return fail("run_id must be a UUID")
	case !isUUID(c.Generation):
		return fail("generation must be a UUID")
	case c.SnapshotAt.IsZero():
		return fail("snapshot_at is required")
	}
	for name, v := range map[string]int64{
		"versions_examined":       c.Counters.VersionsExamined,
		"versions_eligible":       c.Counters.VersionsEligible,
		"object_versions_deleted": c.Counters.ObjectVersionsDeleted,
		"delete_markers_deleted":  c.Counters.DeleteMarkersDeleted,
		"bytes_deleted":           c.Counters.BytesDeleted,
		"batches_completed":       c.Counters.BatchesCompleted,
	} {
		if v < 0 {
			return fail("counters.%s must not be negative", name)
		}
	}
	return nil
}

func strictUnmarshal(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing data after JSON value")
	}
	return nil
}

// isUUID reports whether s is a UUID in its canonical hyphenated form, in
// either case.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !isHexDigit(c) {
				return false
			}
		}
	}
	return true
}

func isHexDigit(c byte) bool {
	switch {
	case '0' <= c && c <= '9', 'a' <= c && c <= 'f', 'A' <= c && c <= 'F':
		return true
	}
	return false
}
