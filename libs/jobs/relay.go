package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/riverqueue/river"

	"github.com/caredai/gstor/libs/core"
)

// Outbox is a tenant's transactional outbox.
type Outbox interface {
	// DrainOutbox hands up to limit entries to fn and removes them if fn
	// succeeds; it returns how many it removed.
	DrainOutbox(ctx context.Context, limit int, fn func(ctx context.Context, entries []core.OutboxEntry) error) (int, error)
}

// Relay moves outbox entries into River.
type Relay struct {
	q *Queue
	// Batch is how many entries one transaction moves; zero means 500.
	Batch int
	// Interval is how often Run looks at an empty outbox; zero means 1s.
	Interval time.Duration
}

// NewRelay returns a relay into q.
func NewRelay(q *Queue) *Relay { return &Relay{q: q} }

// Drain moves outbox entries into River until the outbox is empty, and
// returns how many it moved.
func (r *Relay) Drain(ctx context.Context, o Outbox) (int, error) {
	total := 0
	for {
		n, err := o.DrainOutbox(ctx, r.batch(), r.insert)
		total += n
		if err != nil {
			return total, fmt.Errorf("jobs: relay: %w", err)
		}
		if n < r.batch() {
			return total, nil
		}
	}
}

func (r *Relay) batch() int {
	if r.Batch <= 0 {
		return 500
	}
	return r.Batch
}

func (r *Relay) insert(ctx context.Context, entries []core.OutboxEntry) error {
	params := make([]river.InsertManyParams, 0, len(entries))
	for _, e := range entries {
		a, err := newArgs(e.Kind, e.Payload)
		if err != nil {
			// An entry no worker can run would block the outbox for good.
			r.q.logger.ErrorContext(ctx, "drop outbox entry", "id", e.ID, "kind", e.Kind, "error", err)
			continue
		}
		params = append(params, river.InsertManyParams{Args: a})
	}
	if len(params) == 0 {
		return nil
	}
	if _, err := r.q.client.InsertManyFast(ctx, params); err != nil {
		return fmt.Errorf("insert jobs: %w", err)
	}
	return nil
}

// Run drains o until ctx ends, looking at it again after every Interval.
// Failures are logged and retried at the next look.
func (r *Relay) Run(ctx context.Context, o Outbox, logger *slog.Logger) {
	if logger == nil {
		logger = r.q.logger
	}
	interval := r.Interval
	if interval <= 0 {
		interval = time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := r.Drain(ctx, o); err != nil && ctx.Err() == nil {
			logger.ErrorContext(ctx, "relay outbox", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
