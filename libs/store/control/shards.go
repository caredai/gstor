package control

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/core"
)

// DefaultShardCapacity is the number of slots of a seeded shard.
const DefaultShardCapacity = 10_000

// DefaultLease is how long a reservation holds its slot unconfirmed.
const DefaultLease = time.Minute

// Shards is the shard catalog of the control database: one core.Sharder
// per kind of resource, placing each on the fullest active shard that has
// room, so that shards fill one after another.
type Shards struct {
	pool  *pgxpool.Pool
	lease time.Duration
}

// NewShards returns the catalog of pool, a database migrated with Migrate.
func NewShards(pool *pgxpool.Pool) *Shards { return &Shards{pool: pool, lease: DefaultLease} }

// WithLease returns a catalog whose reservations last lease.
func (s *Shards) WithLease(lease time.Duration) *Shards { return &Shards{pool: s.pool, lease: lease} }

var _ core.Sharder = (*Shards)(nil)

// Seed adds the shards of keys to kind, keeping those that exist.
func (s *Shards) Seed(ctx context.Context, kind string, keys []string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO control.shards (kind, shard_key, capacity)
		SELECT $1, k, $3 FROM unnest($2::text[]) AS k
		ON CONFLICT (kind, shard_key) DO NOTHING`, kind, keys, DefaultShardCapacity)
	if err != nil {
		return fmt.Errorf("control: seed %s shards: %w", kind, err)
	}
	return nil
}

// SetStatus sets a shard's status: active, draining or disabled. Only
// active shards take new resources.
func (s *Shards) SetStatus(ctx context.Context, kind, key, status string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE control.shards SET status = $3 WHERE kind = $1 AND shard_key = $2`, kind, key, status)
	if err != nil {
		return fmt.Errorf("control: set shard status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return core.NotFound("shard", key)
	}
	return nil
}

// ShardStats is the occupancy of a shard.
type ShardStats struct {
	ID       int64
	Kind     string
	Key      string
	Status   string
	Capacity int
	// Used counts confirmed slots; Free the slots a reservation may take.
	Used int
	Free int
}

// freeCapacity is the SQL of a shard s's free slots: those never minted,
// and minted ones without a resource or a live pending reservation.
const freeCapacity = `greatest(s.capacity - s.next_slot + (
	SELECT count(*) FROM control.shard_slots sl
	WHERE sl.shard_id = s.id AND sl.resource_id IS NULL
		AND NOT EXISTS (SELECT 1 FROM control.shard_reservations r
			WHERE r.shard_id = sl.shard_id AND r.slot_no = sl.slot_no
				AND r.status = 'pending' AND r.lease_expires_at > now())), 0)`

// Stats returns the occupancy of kind's shards, in key order.
func (s *Shards) Stats(ctx context.Context, kind string) ([]ShardStats, error) {
	rows, err := s.pool.Query(ctx, `SELECT s.id, s.kind, s.shard_key, s.status, s.capacity,
			(SELECT count(*) FROM control.shard_slots sl WHERE sl.shard_id = s.id AND sl.resource_id IS NOT NULL),
			`+freeCapacity+`
		FROM control.shards s WHERE s.kind = $1 ORDER BY s.shard_key`, kind)
	if err != nil {
		return nil, fmt.Errorf("control: shard stats: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ShardStats, error) {
		var st ShardStats
		err := r.Scan(&st.ID, &st.Kind, &st.Key, &st.Status, &st.Capacity, &st.Used, &st.Free)
		return st, err
	})
	if err != nil {
		return nil, fmt.Errorf("control: shard stats: %w", err)
	}
	return out, nil
}

// Reserve holds a slot for r for the lease. A confirmed reservation, or a
// pending one whose lease runs, is returned as is.
func (s *Shards) Reserve(ctx context.Context, r core.ShardResource) (core.Reservation, error) {
	var out core.Reservation
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "shard:"+r.Tenant+":"+r.ID()); err != nil {
			return err
		}
		var (
			live   bool
			status string
		)
		err := tx.QueryRow(ctx, `SELECT r.id::text, r.shard_id, s.shard_key, r.slot_no, r.status,
				r.status = 'confirmed' OR (r.status = 'pending' AND r.lease_expires_at > now())
			FROM control.shard_reservations r JOIN control.shards s ON s.id = r.shard_id
			WHERE r.tenant_id = $1 AND r.kind = $2 AND r.resource_id = $3`, r.Tenant, r.Kind, r.ID()).
			Scan(&out.ID, &out.Shard.ID, &out.Key, &out.Slot, &status, &live)
		switch {
		case err == nil && live:
			return nil
		case err == nil:
			// Cancelled or expired: its slot is free again.
			if _, err := tx.Exec(ctx, `DELETE FROM control.shard_reservations WHERE id = $1`, out.ID); err != nil {
				return err
			}
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		err = tx.QueryRow(ctx, `SELECT s.id, s.shard_key FROM control.shards s
			WHERE s.kind = $1 AND s.status = 'active' AND `+freeCapacity+` > 0
			ORDER BY `+freeCapacity+`, s.shard_key
			LIMIT 1 FOR UPDATE`, r.Kind).Scan(&out.Shard.ID, &out.Key)
		if errors.Is(err, pgx.ErrNoRows) {
			return core.NoAvailableShard()
		}
		if err != nil {
			return err
		}
		// Reuse a free slot, else mint the next one.
		err = tx.QueryRow(ctx, `UPDATE control.shard_slots sl SET tenant_id = $2
			FROM (SELECT slot_no FROM control.shard_slots f
				WHERE f.shard_id = $1 AND f.resource_id IS NULL
					AND NOT EXISTS (SELECT 1 FROM control.shard_reservations r
						WHERE r.shard_id = f.shard_id AND r.slot_no = f.slot_no
							AND r.status = 'pending' AND r.lease_expires_at > now())
				ORDER BY slot_no LIMIT 1 FOR UPDATE SKIP LOCKED) pick
			WHERE sl.shard_id = $1 AND sl.slot_no = pick.slot_no
			RETURNING sl.slot_no`, out.Shard.ID, r.Tenant).Scan(&out.Slot)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `WITH minted AS (
					UPDATE control.shards SET next_slot = next_slot + 1
					WHERE id = $1 AND next_slot < capacity
					RETURNING next_slot - 1 AS slot_no)
				INSERT INTO control.shard_slots (shard_id, slot_no, tenant_id)
				SELECT $1, slot_no, $2 FROM minted RETURNING slot_no`, out.Shard.ID, r.Tenant).Scan(&out.Slot)
			if errors.Is(err, pgx.ErrNoRows) {
				return core.NoAvailableShard()
			}
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM control.shard_reservations
			WHERE shard_id = $1 AND slot_no = $2`, out.Shard.ID, out.Slot); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO control.shard_reservations
				(kind, tenant_id, resource_id, shard_id, slot_no, lease_expires_at)
			VALUES ($1, $2, $3, $4, $5, now() + $6 * interval '1 millisecond')
			RETURNING id::text`, r.Kind, r.Tenant, r.ID(), out.Shard.ID, out.Slot, s.lease.Milliseconds()).Scan(&out.ID)
	})
	if err != nil {
		if _, ok := errors.AsType[*core.Error](err); ok {
			return core.Reservation{}, err
		}
		return core.Reservation{}, fmt.Errorf("control: reserve shard slot: %w", err)
	}
	return out, nil
}

// Confirm assigns the reserved slot to r. It fails when the reservation
// is gone, cancelled or past its lease; an expired slot is freed.
func (s *Shards) Confirm(ctx context.Context, reservationID string, r core.ShardResource) error {
	lapsed := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		lapsed = false
		var (
			status  string
			expired bool
			shard   int64
			slot    int
		)
		err := tx.QueryRow(ctx, `SELECT status, lease_expires_at <= now(), shard_id, slot_no
			FROM control.shard_reservations WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, reservationID, r.Tenant).
			Scan(&status, &expired, &shard, &slot)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return errors.New("reservation not found")
		case err != nil:
			return err
		case status == "confirmed":
			return nil
		case status != "pending":
			return fmt.Errorf("reservation is %s", status)
		case expired:
			// Free the slot and commit, then report.
			lapsed = true
			return freeSlot(ctx, tx, shard, slot)
		}
		if _, err := tx.Exec(ctx, `UPDATE control.shard_slots SET resource_id = $3, tenant_id = $4
			WHERE shard_id = $1 AND slot_no = $2`, shard, slot, r.ID(), r.Tenant); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE control.shard_reservations SET status = 'confirmed' WHERE id = $1`, reservationID)
		return err
	})
	if err == nil && lapsed {
		err = errExpired
	}
	if err != nil {
		return fmt.Errorf("control: confirm reservation %s: %w", reservationID, err)
	}
	return nil
}

// errExpired reports a reservation confirmed past its lease.
var errExpired = errors.New("reservation lease expired")

func freeSlot(ctx context.Context, tx pgx.Tx, shard int64, slot int) error {
	if _, err := tx.Exec(ctx, `UPDATE control.shard_slots SET resource_id = NULL, tenant_id = NULL
		WHERE shard_id = $1 AND slot_no = $2`, shard, slot); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM control.shard_reservations WHERE shard_id = $1 AND slot_no = $2`, shard, slot)
	return err
}

// Cancel releases a pending reservation; others are left alone.
func (s *Shards) Cancel(ctx context.Context, reservationID string) error {
	if reservationID == "" {
		return nil
	}
	if _, err := s.pool.Exec(ctx, `UPDATE control.shard_reservations SET status = 'cancelled'
		WHERE id = $1 AND status = 'pending'`, reservationID); err != nil {
		return fmt.Errorf("control: cancel reservation: %w", err)
	}
	return nil
}

// Free releases the slot r holds on shard, and its reservation.
func (s *Shards) Free(ctx context.Context, shard int64, r core.ShardResource) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE control.shard_slots SET resource_id = NULL, tenant_id = NULL
			WHERE shard_id = $1 AND resource_id = $2 AND tenant_id = $3`, shard, r.ID(), r.Tenant); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM control.shard_reservations
			WHERE shard_id = $1 AND resource_id = $2 AND tenant_id = $3 AND kind = $4`, shard, r.ID(), r.Tenant, r.Kind)
		return err
	})
	if err != nil {
		return fmt.Errorf("control: free shard slot: %w", err)
	}
	return nil
}

// Find returns the shard of a confirmed resource, or nil.
func (s *Shards) Find(ctx context.Context, r core.ShardResource) (*core.Shard, error) {
	var sh core.Shard
	err := s.pool.QueryRow(ctx, `SELECT s.id, s.shard_key FROM control.shard_slots sl
		JOIN control.shards s ON s.id = sl.shard_id
		WHERE sl.tenant_id = $1 AND sl.resource_id = $2 AND s.kind = $3 LIMIT 1`, r.Tenant, r.ID(), r.Kind).Scan(&sh.ID, &sh.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("control: find shard: %w", err)
	}
	return &sh, nil
}

// Allocations returns up to limit confirmed reservations of kind whose
// slot still holds their resource, in reservation ID order after after.
// Empty tenant and zero shard match every tenant and shard.
func (s *Shards) Allocations(ctx context.Context, kind, tenant string, shard int64, after string, limit int) ([]core.ShardAllocation, error) {
	if after == "" {
		after = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := s.pool.Query(ctx, `SELECT `+allocationColumns+allocationJoin+`
		WHERE r.kind = $1 AND r.status = 'confirmed'
			AND ($2 = '' OR r.tenant_id = $2) AND ($3 = 0 OR r.shard_id = $3)
			AND r.id > $4::uuid
		ORDER BY r.id LIMIT $5`, kind, tenant, shard, after, limit)
	if err != nil {
		return nil, fmt.Errorf("control: list shard allocations: %w", err)
	}
	out, err := pgx.CollectRows(rows, scanAllocation)
	if err != nil {
		return nil, fmt.Errorf("control: list shard allocations: %w", err)
	}
	return out, nil
}

const allocationColumns = `r.id::text, r.shard_id, s.shard_key, r.slot_no, r.tenant_id, r.resource_id`

const allocationJoin = `
		FROM control.shard_reservations r
		JOIN control.shards s ON s.id = r.shard_id AND s.kind = r.kind
		JOIN control.shard_slots sl ON sl.shard_id = r.shard_id AND sl.slot_no = r.slot_no
			AND sl.tenant_id = r.tenant_id AND sl.resource_id = r.resource_id`

func scanAllocation(row pgx.CollectableRow) (core.ShardAllocation, error) {
	var a core.ShardAllocation
	err := row.Scan(&a.ReservationID, &a.Shard.ID, &a.Shard.Key, &a.Slot, &a.Tenant, &a.ResourceID)
	return a, err
}

// Reclaim locks a confirmed allocation of kind and asks check whether to
// free its slot, which it then does in the same transaction. It reports
// false when the allocation is gone or changed. Waits for locks are short:
// one that runs out fails with core.ErrLockTimeout, so that the caller can
// skip the allocation.
func (s *Shards) Reclaim(ctx context.Context, kind, reservationID string,
	check func(ctx context.Context, a core.ShardAllocation) (bool, error),
) (bool, error) {
	found := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+allocationColumns+allocationJoin+`
			WHERE r.id = $1 AND r.kind = $2 AND r.status = 'confirmed'
			FOR UPDATE OF sl, r`, reservationID, kind)
		if err != nil {
			return err
		}
		as, err := pgx.CollectRows(rows, scanAllocation)
		if err != nil || len(as) == 0 {
			return err
		}
		found = true
		free, err := check(ctx, as[0])
		if err != nil || !free {
			return err
		}
		return freeSlot(ctx, tx, as[0].Shard.ID, as[0].Slot)
	})
	if pe, ok := errors.AsType[*pgconn.PgError](err); ok && (pe.Code == "55P03" || pe.Code == "57014") {
		return false, core.LockTimeout().Wrap(err)
	}
	if err != nil {
		return false, fmt.Errorf("control: reclaim shard slot: %w", err)
	}
	return found, nil
}
