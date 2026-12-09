package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/caredai/gstor/libs/core"
)

// DrainOutbox takes up to limit of the oldest outbox entries, hands them to
// fn and deletes them if fn succeeds, all in one transaction. Entries
// another drain holds are skipped, so drains may run concurrently. It
// returns how many entries it drained.
//
// fn's effects lie outside the transaction: when the transaction fails
// after fn succeeds, the entries stay and are handed out again. Consumers
// must therefore tolerate an entry more than once.
func (d *DB) DrainOutbox(ctx context.Context, limit int, fn func(ctx context.Context, entries []core.OutboxEntry) error) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		c := &conn{q: tx, tenant: d.tenant}
		if err := c.setup(ctx, core.RoleService, d.cfg.StatementTimeout); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id, kind, payload::text FROM storage.job_outbox
			ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return fmt.Errorf("read outbox: %w", err)
		}
		entries, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (core.OutboxEntry, error) {
			var e core.OutboxEntry
			var payload string
			err := r.Scan(&e.ID, &e.Kind, &payload)
			e.Payload = []byte(payload)
			return e, err
		})
		if err != nil {
			return fmt.Errorf("read outbox: %w", err)
		}
		if len(entries) == 0 {
			return nil
		}
		if err := fn(ctx, entries); err != nil {
			return err
		}
		ids := make([]int64, len(entries))
		for i, e := range entries {
			ids[i] = e.ID
		}
		if _, err := tx.Exec(ctx, `DELETE FROM storage.job_outbox WHERE id = ANY($1)`, ids); err != nil {
			return fmt.Errorf("delete outbox entries: %w", err)
		}
		n = len(entries)
		return nil
	})
	if err != nil {
		return 0, mapError(err)
	}
	return n, nil
}
